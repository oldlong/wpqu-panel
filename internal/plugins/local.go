package plugins

// 本机私有插件包（1.10.3）
//
// 有些插件不适合放到公开市场：客户定制、内部工具、还在试用。这类包走
// 「导入 zip」的路径 —— 面板只校验结构，不要求发布签名，落到 data 目录里，
// 之后和官方插件一样安装/卸载，但永远不会被上传。
//
// 目录结构：
//   <data>/plugin-pkgs/index.json          私有包清单（含 plugin.json 副本）
//   <data>/plugin-pkgs/<id>/<version>.zip  归一化后的包（去外层目录、CRLF→LF、脚本 0755）
//   <data>/plugins/<id>/                   解压后的插件目录，与官方插件同一套

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// MaxUploadSize 单次导入的插件包上限。
const MaxUploadSize = 32 << 20

// LocalPackage 是一个已导入的私有插件包。
type LocalPackage struct {
	Manifest   Manifest `json:"manifest"`
	File       string   `json:"file"` // 相对 plugin-pkgs 的路径
	SHA256     string   `json:"sha256"`
	Size       int64    `json:"size"`
	UploadedAt string   `json:"uploadedAt"`
}

type localStore struct {
	Schema   int            `json:"schema"`
	Packages []LocalPackage `json:"packages"`
}

func (m *Manager) pkgDir() string   { return filepath.Join(m.DataDir, "plugin-pkgs") }
func (m *Manager) pkgIndex() string { return filepath.Join(m.pkgDir(), "index.json") }

func (m *Manager) loadLocal() localStore {
	s := localStore{Schema: 1}
	if raw, err := os.ReadFile(m.pkgIndex()); err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	if s.Packages == nil {
		s.Packages = []LocalPackage{}
	}
	return s
}

func (m *Manager) writeLocal(s localStore) error {
	if err := os.MkdirAll(m.pkgDir(), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(s, "", "  ")
	raw = append(raw, '\n')
	tmp := m.pkgIndex() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.pkgIndex())
}

// Locals 返回本机导入的私有插件清单，已填好 Local 标记与包信息，
// 可以直接当成市场条目使用。
func (m *Manager) Locals() []Manifest {
	s := m.loadLocal()
	out := make([]Manifest, 0, len(s.Packages))
	for i := range s.Packages {
		p := s.Packages[i]
		mf := p.Manifest
		mf.Local = true
		mf.Package = Package{URL: "local:" + mf.ID, SHA256: p.SHA256, Size: p.Size}
		out = append(out, mf)
	}
	return out
}

// LocalPackageInfo 是导入结果里回给界面的附加信息。
type LocalPackageInfo struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Version    string `json:"version"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	UploadedAt string `json:"uploadedAt"`
	Refreshed  bool   `json:"refreshed"`
}

// ---------------------------------------------------------------- 校验 / 归一化

type zipEntry struct {
	name string
	f    *zip.File
}

// inspectPackage 校验一个上传的 zip 是否为合规插件包，并返回归一化后的字节。
// 允许「压缩包里只套了一层文件夹」这种最常见的误打包方式。
func inspectPackage(data []byte) ([]byte, Manifest, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, Manifest{}, errors.New("不是合法的 zip 文件")
	}
	if len(zr.File) > 800 {
		return nil, Manifest{}, errors.New("插件包文件过多（上限 800 个）")
	}

	all := map[string]*zip.File{}
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		name = strings.TrimPrefix(name, "./")
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		segs := strings.Split(name, "/")
		bad := false
		skipped := false
		for _, s := range segs {
			if s == ".." || s == "" {
				bad = true
			}
			// 打 zip 时最爱带进来的垃圾
			if s == "__MACOSX" || s == ".DS_Store" || s == "Thumbs.db" {
				skipped = true
			}
		}
		if bad {
			return nil, Manifest{}, fmt.Errorf("插件包含非法路径：%s", f.Name)
		}
		if strings.HasPrefix(name, "/") {
			return nil, Manifest{}, fmt.Errorf("插件包含非法路径：%s", f.Name)
		}
		if skipped {
			continue
		}
		all[name] = f
	}

	// 找最浅的那个 plugin.json
	root := ""
	for name := range all {
		if path.Base(name) != "plugin.json" {
			continue
		}
		if root == "" || strings.Count(name, "/") < strings.Count(root, "/") {
			root = name
		}
	}
	if root == "" {
		return nil, Manifest{}, errors.New("包里找不到 plugin.json：它应该放在压缩包根目录")
	}
	prefix := ""
	if i := strings.LastIndex(root, "/"); i >= 0 {
		prefix = root[:i+1]
	}

	kept := map[string]*zip.File{}
	var total int64
	for name, f := range all {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		rel := name[len(prefix):]
		if rel == "" {
			continue
		}
		total += int64(f.UncompressedSize64)
		if total > 64<<20 {
			return nil, Manifest{}, errors.New("插件包解压后超过 64 MB")
		}
		kept[rel] = f
	}

	rawMf, err := readEntry(kept["plugin.json"])
	if err != nil {
		return nil, Manifest{}, errors.New("读不出 plugin.json：" + err.Error())
	}
	var mf Manifest
	if err := json.Unmarshal(rawMf, &mf); err != nil {
		return nil, Manifest{}, errors.New("plugin.json 不是合法 JSON：" + err.Error())
	}
	if err := checkManifest(&mf, kept); err != nil {
		return nil, Manifest{}, err
	}

	out, err := rebuildZip(kept)
	if err != nil {
		return nil, Manifest{}, err
	}
	return out, mf, nil
}

// checkManifest 按插件规范做结构校验。这里只拦「装上去一定出事」的错误，
// 文案尽量指出改哪一行，因为传私有包的人通常就是作者本人。
func checkManifest(mf *Manifest, files map[string]*zip.File) error {
	if !ValidID(mf.ID) {
		return fmt.Errorf("插件 id「%s」不合法：只能用小写字母、数字和连字符，2-64 位", mf.ID)
	}
	if strings.TrimSpace(mf.Version) == "" {
		return errors.New("plugin.json 缺少 version")
	}
	if strings.ContainsAny(mf.Version, `/\ `) || strings.Contains(mf.Version, "..") {
		return errors.New("version 不能包含空格、斜杠或 ..")
	}
	if len(mf.Name) == 0 {
		return errors.New("plugin.json 缺少 name（多语言名称）")
	}

	if mf.Install == nil && (mf.UI == nil || mf.UI.Entry == "") {
		return errors.New("这个包既没有 install 步骤也没有 ui.entry，不是可安装的插件")
	}
	if mf.Install != nil {
		if len(mf.Install.Steps) == 0 {
			return errors.New("install.steps 是空的")
		}
		for _, st := range mf.Install.Steps {
			if err := checkScript(files, st.File, "install.steps"); err != nil {
				return err
			}
		}
		for _, st := range mf.Install.Uninstall {
			if err := checkScript(files, st.File, "install.uninstall"); err != nil {
				return err
			}
		}
	}
	if mf.UI != nil && mf.UI.Entry != "" {
		rel := strings.TrimPrefix(path.Clean("/"+mf.UI.Entry), "/")
		f, ok := files[rel]
		if !ok {
			return fmt.Errorf("ui.entry 指向的文件不在包里：%s", mf.UI.Entry)
		}
		if f.UncompressedSize64 == 0 {
			return fmt.Errorf("ui.entry 是空文件：%s", mf.UI.Entry)
		}
	}
	return nil
}

func checkScript(files map[string]*zip.File, rel, where string) error {
	if strings.TrimSpace(rel) == "" {
		return fmt.Errorf("%s 里有空的 file 字段", where)
	}
	clean := strings.TrimPrefix(path.Clean("/"+rel), "/")
	f, ok := files[clean]
	if !ok {
		return fmt.Errorf("%s 引用的脚本不在包里：%s", where, rel)
	}
	if f.UncompressedSize64 == 0 {
		return fmt.Errorf("%s 引用的脚本是空文件：%s", where, rel)
	}
	return nil
}

func readEntry(f *zip.File) ([]byte, error) {
	if f == nil {
		return nil, errors.New("文件不存在")
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, 1<<20))
}

// rebuildZip 重新打一份干净的包：固定时间戳、文本转 LF、脚本可执行。
// 这样同一份内容多次导入的哈希一致，也顺手清掉 Windows 打 zip 留下的 CRLF。
func rebuildZip(files map[string]*zip.File) ([]byte, error) {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range names {
		f := files[name]
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("读 %s 失败：%w", name, err)
		}
		raw, err := io.ReadAll(io.LimitReader(rc, 8<<20))
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("读 %s 失败：%w", name, err)
		}
		switch strings.ToLower(path.Ext(name)) {
		case ".sh", ".js", ".mjs", ".json", ".md", ".conf", ".service", ".txt":
			raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		}
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		if strings.HasSuffix(name, ".sh") {
			h.SetMode(0o755)
		} else {
			h.SetMode(0o644)
		}
		h.Modified = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		w, err := zw.CreateHeader(h)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(raw); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---------------------------------------------------------------- 导入 / 删除 / 解压

// Upload 导入一个私有插件包。失败时不会在盘上留下任何残留。
func (m *Manager) Upload(data []byte) (*LocalPackageInfo, error) {
	if len(data) == 0 {
		return nil, errors.New("没有收到文件内容")
	}
	if int64(len(data)) > MaxUploadSize {
		return nil, fmt.Errorf("插件包超过 %d MB", MaxUploadSize>>20)
	}
	if len(data) < 4 || data[0] != 'P' || data[1] != 'K' {
		return nil, errors.New("不是 zip 文件（请选择 .zip 格式的插件包）")
	}

	norm, mf, err := inspectPackage(data)
	if err != nil {
		return nil, err
	}
	// 包内自带的 package 字段是官方市场的地址，私有包不该带着它
	mf.Package = Package{}
	sum := sha256.Sum256(norm)
	sumHex := hex.EncodeToString(sum[:])

	dir := filepath.Join(m.pkgDir(), mf.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// 一个 id 只留最新的一份包
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	rel := mf.ID + "/" + mf.Version + ".zip"
	full := filepath.Join(m.pkgDir(), filepath.FromSlash(rel))
	if err := os.WriteFile(full, norm, 0o600); err != nil {
		return nil, err
	}

	s := m.loadLocal()
	pkg := LocalPackage{
		Manifest:   mf,
		File:       rel,
		SHA256:     sumHex,
		Size:       int64(len(norm)),
		UploadedAt: time.Now().Format("2006-01-02 15:04:05"),
	}
	kept := make([]LocalPackage, 0, len(s.Packages)+1)
	for _, p := range s.Packages {
		if p.Manifest.ID != mf.ID {
			kept = append(kept, p)
		}
	}
	kept = append(kept, pkg)
	sort.Slice(kept, func(i, j int) bool { return kept[i].Manifest.ID < kept[j].Manifest.ID })
	s.Packages = kept
	if err := m.writeLocal(s); err != nil {
		_ = os.Remove(full)
		return nil, err
	}

	info := &LocalPackageInfo{
		ID: mf.ID, Name: pickAny(mf.Name), Version: mf.Version,
		SHA256: sumHex, Size: int64(len(norm)), UploadedAt: pkg.UploadedAt,
	}

	// 面板里已经解压过这个插件：直接用新包覆盖，避免 UI 页签继续跑旧代码
	if m.IsInstalled(mf.ID) {
		_ = os.RemoveAll(m.localPath(mf.ID))
		mf.Local = true
		mf.Package = Package{URL: "local:" + mf.ID, SHA256: sumHex, Size: int64(len(norm))}
		if _, err := m.ensureLocal(mf); err == nil {
			info.Refreshed = true
		}
	}
	return info, nil
}

// RemoveLocal 删除一个私有插件包（含面板里已解压的那一份）。
func (m *Manager) RemoveLocal(id string) error {
	if !ValidID(id) {
		return errors.New("插件 id 不合法")
	}
	s := m.loadLocal()
	found := false
	kept := make([]LocalPackage, 0, len(s.Packages))
	for _, p := range s.Packages {
		if p.Manifest.ID == id {
			found = true
			continue
		}
		kept = append(kept, p)
	}
	if !found {
		return errors.New("本机没有这个私有插件包")
	}
	s.Packages = kept
	if err := m.writeLocal(s); err != nil {
		return err
	}
	_ = os.RemoveAll(filepath.Join(m.pkgDir(), id))
	// 已解压的目录也一起清掉：它来自这份私有包，留着会变成清单外的幽灵插件
	_ = os.RemoveAll(m.localPath(id))
	inst := m.Installed()
	if _, ok := inst[id]; ok {
		delete(inst, id)
		_ = m.writeInstalled(inst)
	}
	return nil
}

// ensureLocal 从私有包解压到 <data>/plugins/<id>。
func (m *Manager) ensureLocal(p Manifest) (string, error) {
	if !ValidID(p.ID) {
		return "", errors.New("插件 id 不合法")
	}
	dest := m.localPath(p.ID)
	if inst, ok := m.Installed()[p.ID]; ok && inst.Version == p.Version {
		if _, err := os.Stat(filepath.Join(dest, "plugin.json")); err == nil {
			return dest, nil
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	s := m.loadLocal()
	var ent *LocalPackage
	for i := range s.Packages {
		if s.Packages[i].Manifest.ID == p.ID {
			ent = &s.Packages[i]
			break
		}
	}
	if ent == nil {
		return "", fmt.Errorf("本机没有插件 %s 的私有包，请重新导入", p.ID)
	}
	raw, err := os.ReadFile(filepath.Join(m.pkgDir(), filepath.FromSlash(ent.File)))
	if err != nil {
		return "", errors.New("私有插件包已丢失，请重新导入")
	}
	sum := sha256.Sum256(raw)
	got := hex.EncodeToString(sum[:])
	if ent.SHA256 != "" && !strings.EqualFold(got, ent.SHA256) {
		return "", fmt.Errorf("私有插件包已损坏（期望 %s…，实际 %s…）", short(ent.SHA256), short(got))
	}

	stage := filepath.Join(m.Dir, ".staging-"+p.ID)
	_ = os.RemoveAll(stage)
	if err := unzip(raw, stage); err != nil {
		_ = os.RemoveAll(stage)
		return "", err
	}
	innerRaw, err := os.ReadFile(filepath.Join(stage, "plugin.json"))
	if err != nil {
		_ = os.RemoveAll(stage)
		return "", errors.New("私有包内缺少 plugin.json")
	}
	var inner Manifest
	if err := json.Unmarshal(innerRaw, &inner); err != nil {
		_ = os.RemoveAll(stage)
		return "", errors.New("私有包内的 plugin.json 无法解析")
	}
	if inner.ID != p.ID {
		_ = os.RemoveAll(stage)
		return "", fmt.Errorf("私有包 id（%s）与清单（%s）不一致", inner.ID, p.ID)
	}

	if err := os.RemoveAll(dest); err != nil {
		_ = os.RemoveAll(stage)
		return "", err
	}
	if err := os.Rename(stage, dest); err != nil {
		_ = os.RemoveAll(stage)
		return "", err
	}
	m.recordInstalled(p.ID, ent.Manifest.Version)
	return dest, nil
}

func pickAny(m map[string]string) string {
	for _, k := range []string{"zh-CN", "zh", "en"} {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	for _, v := range m {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
