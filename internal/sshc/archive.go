package sshc

import (
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
)

/* 压缩 / 解压
 *
 * 全部走系统自带命令（tar / gzip / xz / unzip），不往服务器装东西，
 * 也不用把文件拉回本机再打包——那样大目录根本传不动。
 *
 * 安全上做两件事：
 *  1. 包内条目先列一遍，出现绝对路径或 ".." 就整个拒绝（zip-slip）；
 *  2. 压缩时不接受把包写进被压缩目录里面（否则 tar 会边写边读，包越滚越大）。
 */

// archiveExts 是允许生成的格式 → 扩展名。7z/rar 只解不压（压缩端工具不普及）。
var archiveExts = map[string]string{
	"tar.gz":  ".tar.gz",
	"tar.bz2": ".tar.bz2",
	"tar.xz":  ".tar.xz",
	"tar":     ".tar",
	"zip":     ".zip",
}

// ArchiveKind 按文件名推断压缩格式，认不出来返回空串。
func ArchiveKind(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.HasSuffix(n, ".tar.gz"), strings.HasSuffix(n, ".tgz"):
		return "tar.gz"
	case strings.HasSuffix(n, ".tar.bz2"), strings.HasSuffix(n, ".tbz2"), strings.HasSuffix(n, ".tbz"):
		return "tar.bz2"
	case strings.HasSuffix(n, ".tar.xz"), strings.HasSuffix(n, ".txz"):
		return "tar.xz"
	case strings.HasSuffix(n, ".tar"):
		return "tar"
	case strings.HasSuffix(n, ".zip"):
		return "zip"
	case strings.HasSuffix(n, ".gz"):
		return "gz"
	case strings.HasSuffix(n, ".xz"):
		return "xz"
	}
	return ""
}

// InvalidInputError 表示参数本身不合规（路径、格式、目标已存在等）。
// HTTP 层据此返回 400，而不是当成服务器内部错误。
type InvalidInputError struct{ msg string }

func (e *InvalidInputError) Error() string { return e.msg }

func invalidf(format string, a ...any) error {
	return &InvalidInputError{msg: fmt.Sprintf(format, a...)}
}

// ArchiveResult 是压缩 / 解压的结果。
type ArchiveResult struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	Items int    `json:"items"`
}

// ExtForFormat 返回格式对应的扩展名。
func ExtForFormat(format string) string { return archiveExts[format] }

// Compress 把 sources（绝对路径）压成 dest。format ∈ tar.gz / tar.bz2 / tar.xz / tar / zip。
func (p *Pool) Compress(server Server, sources []string, dest, format string, overwrite bool) (*ArchiveResult, error) {
	if _, ok := archiveExts[format]; !ok {
		return nil, invalidf("不支持的压缩格式：%s（可选 tar.gz / tar.bz2 / tar.xz / tar / zip）", format)
	}
	if len(sources) == 0 {
		return nil, invalidf("请先选择要压缩的文件或目录")
	}
	if len(sources) > 200 {
		return nil, invalidf("一次最多压缩 200 项，请分批操作")
	}
	dest = strings.TrimSpace(dest)
	if !strings.HasPrefix(dest, "/") {
		return nil, invalidf("归档文件必须是绝对路径")
	}
	if strings.HasSuffix(dest, "/") {
		return nil, invalidf("归档文件要写成文件名，不能以 / 结尾")
	}
	dest = path.Clean(dest)

	items := make([]string, 0, len(sources))
	for _, s := range sources {
		s = strings.TrimSpace(s)
		// 先认根目录：TrimRight 之后 "/" 会变成空串，落到下面就成了“不是绝对路径”
		if s == "/" {
			return nil, invalidf("不能压缩根目录")
		}
		s = strings.TrimRight(s, "/")
		if s == "" || !strings.HasPrefix(s, "/") {
			return nil, invalidf("路径必须是绝对路径")
		}
		s = path.Clean(s)
		if s == "/" {
			return nil, invalidf("不能压缩根目录")
		}
		// 包写进被压缩的目录里：会在读取时不断把自己算进去
		if dest == s || strings.HasPrefix(dest, s+"/") {
			return nil, invalidf("归档文件不能放在被压缩的目录里：%s", s)
		}
		items = append(items, s)
	}

	// 源都在同一层时用 -C 进去按相对名打包，解开不会带一长串 /var/www/...
	parent := path.Dir(items[0])
	for _, s := range items[1:] {
		parent = commonDir(parent, path.Dir(s))
	}
	bases := make([]string, 0, len(items))
	for _, s := range items {
		rel := strings.TrimPrefix(s, strings.TrimSuffix(parent, "/")+"/")
		bases = append(bases, "./"+rel)
	}

	// 目标目录必须存在（不替用户造目录，免得打错路径也“成功”）
	if st, err := p.StatPath(server, path.Dir(dest)); err != nil {
		return nil, invalidf("归档目录不存在：%s", path.Dir(dest))
	} else if st.Type != "dir" {
		return nil, invalidf("归档目录不是目录：%s", path.Dir(dest))
	}
	existedBefore := false
	if st, err := p.StatPath(server, dest); err == nil && st.Type == "file" {
		existedBefore = true
		if !overwrite {
			return nil, invalidf("已存在同名文件：%s（勾选“覆盖”可替换）", dest)
		}
	}

	var cmd string
	if format == "zip" {
		if err := p.requireTool(server, "zip"); err != nil {
			return nil, invalidf("服务器上没有 zip 命令，请改用 tar.gz（tar 是系统自带的）")
		}
		args := make([]string, 0, len(bases)+4)
		args = append(args, "zip", "-r", "-q")
		if overwrite {
			// zip 默认会更新已有包，先删掉保证是全新的一份
			cmd = "rm -f -- " + ShellQuote(dest) + " && "
		}
		args = append(args, ShellQuote(dest))
		for _, b := range bases {
			args = append(args, ShellQuote(b))
		}
		cmd += "cd " + ShellQuote(parent) + " && " + strings.Join(args, " ")
	} else {
		flag := map[string]string{"tar.gz": "z", "tar.bz2": "j", "tar.xz": "J", "tar": ""}[format]
		cmd = "tar -c" + flag + "f " + ShellQuote(dest) + " -C " + ShellQuote(parent)
		if overwrite {
			cmd = "rm -f -- " + ShellQuote(dest) + " && " + cmd
		}
		cmd += " --"
		for _, b := range bases {
			cmd += " " + ShellQuote(b)
		}
	}

	res, err := p.Exec(server, WithRoot(server, cmd), &ExecOptions{Timeout: 10 * time.Minute})
	if err != nil || res.Code != 0 {
		// tar/zip 报错时常常已经建了个空包，留着会在文件列表里冒充“压缩完成”
		if !existedBefore {
			cleanup := "rm -f -- " + ShellQuote(dest)
			_, _ = p.Exec(server, WithRoot(server, cleanup), &ExecOptions{Timeout: 30 * time.Second})
		}
		if err != nil {
			return nil, fmt.Errorf("压缩失败：%v", err)
		}
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		if msg == "" {
			msg = "压缩失败"
		}
		return nil, errors.New(firstLines(msg, 3))
	}
	st, err := p.StatPath(server, dest)
	if err != nil {
		return nil, invalidf("压缩命令已执行，但找不到生成的包：%s", dest)
	}
	return &ArchiveResult{Path: dest, Size: st.Size, Items: len(items)}, nil
}

// Extract 把 archive 解到 dest（目录不存在会自动建）。
func (p *Pool) Extract(server Server, archive, dest string, overwrite bool) (*ArchiveResult, error) {
	archive = path.Clean(strings.TrimSpace(archive))
	if !strings.HasPrefix(archive, "/") {
		return nil, invalidf("压缩包必须是绝对路径")
	}
	kind := ArchiveKind(path.Base(archive))
	dest = path.Clean(strings.TrimSpace(dest))
	if !strings.HasPrefix(dest, "/") {
		return nil, invalidf("目标目录必须是绝对路径")
	}

	// 先看文件本身，再判断格式：把目录拖进「解压」时应当提示“这是目录”，
	// 而不是含糊的“不支持该格式”。
	st, err := p.StatPath(server, archive)
	if err != nil {
		return nil, invalidf("压缩包不存在或无权访问：%s", path.Base(archive))
	}
	if st.Type == "dir" {
		return nil, invalidf("这是目录，不是压缩包")
	}
	if kind == "" {
		return nil, invalidf("不支持的压缩包格式（支持 zip / tar / tar.gz / tar.bz2 / tar.xz / gz / xz）")
	}
	if err := p.EnsureDir(server, dest); err != nil {
		return nil, err
	}

	// 条目预检：绝对路径 / ".." 一律拒绝，顺便把条目数带回来
	count, err := p.inspectArchive(server, archive, kind)
	if err != nil {
		return nil, err
	}

	var cmd string
	switch kind {
	case "zip":
		if err := p.requireTool(server, "unzip"); err != nil {
			return nil, invalidf("服务器上没有 unzip 命令，装一个再解压（apt-get install -y unzip）")
		}
		flag := "-n"
		if overwrite {
			flag = "-o"
		}
		cmd = "unzip -q " + flag + " " + ShellQuote(archive) + " -d " + ShellQuote(dest)
	case "gz", "xz":
		tool := "gzip"
		if kind == "xz" {
			tool = "xz"
		}
		if err := p.requireTool(server, tool); err != nil {
			return nil, invalidf("服务器上没有 %s 命令", tool)
		}
		out := path.Join(dest, strings.TrimSuffix(path.Base(archive), "."+kind))
		if !overwrite {
			if _, err := p.StatPath(server, out); err == nil {
				return nil, invalidf("目标文件已存在：%s（勾选“覆盖”可替换）", out)
			}
		}
		cmd = tool + " -dc " + ShellQuote(archive) + " > " + ShellQuote(out)
	default:
		flag := map[string]string{"tar.gz": "z", "tar.bz2": "j", "tar.xz": "J", "tar": ""}[kind]
		keep := "--skip-old-files"
		if overwrite {
			keep = "--overwrite"
		}
		cmd = "tar -x" + flag + "f " + ShellQuote(archive) + " -C " + ShellQuote(dest) + " " + keep
	}

	res, err := p.Exec(server, WithRoot(server, cmd), &ExecOptions{Timeout: 10 * time.Minute})
	if err != nil {
		return nil, fmt.Errorf("解压失败：%v", err)
	}
	if res.Code != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		if msg == "" {
			msg = "解压失败"
		}
		return nil, errors.New(firstLines(msg, 3))
	}
	return &ArchiveResult{Path: dest, Items: count}, nil
}

// inspectArchive 列出包内条目并检查路径穿越；返回条目数。
// 名单本身不回传（几万行的输出没必要过一遍网络），只在 awk 里统计。
func (p *Pool) inspectArchive(server Server, archive, kind string) (int, error) {
	var listCmd string
	switch kind {
	case "zip":
		if err := p.requireTool(server, "unzip"); err != nil {
			return 0, invalidf("服务器上没有 unzip 命令，装一个再解压（apt-get install -y unzip）")
		}
		listCmd = "unzip -Z1 " + ShellQuote(archive)
	case "gz", "xz":
		return 1, nil
	default:
		flag := map[string]string{"tar.gz": "z", "tar.bz2": "j", "tar.xz": "J", "tar": ""}[kind]
		listCmd = "tar -t" + flag + "f " + ShellQuote(archive)
	}

	// 逐行查：以 / 开头，或任何一段是 ..，都算不安全
	awk := `awk 'BEGIN{bad=0} {if (substr($0,1,1)=="/") bad=1; n=split($0,p,"/"); ` +
		`for(i=1;i<=n;i++) if (p[i]=="..") bad=1} END{printf "BAD=%d\nN=%d\n", bad, NR}'`
	cmd := listCmd + " 2>/dev/null | " + awk
	res, err := p.Exec(server, WithRoot(server, cmd), &ExecOptions{Timeout: 3 * time.Minute})
	if err != nil {
		return 0, fmt.Errorf("读取包内清单失败：%v", err)
	}
	if res.Code != 0 {
		return 0, invalidf("读取包内清单失败，文件可能已损坏或不是该格式的压缩包")
	}
	bad, count := 0, 0
	for _, line := range strings.Split(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "BAD="); ok {
			bad, _ = strconv.Atoi(v)
		} else if v, ok := strings.CutPrefix(line, "N="); ok {
			count, _ = strconv.Atoi(v)
		}
	}
	if bad != 0 {
		return 0, invalidf("包内含有绝对路径或 ../ 条目，为防止写到目标目录外，已拒绝解压")
	}
	if count == 0 {
		return 0, invalidf("这个压缩包是空的")
	}
	return count, nil
}

// requireTool 检查远端命令是否存在。
func (p *Pool) requireTool(server Server, name string) error {
	res, err := p.Exec(server, "command -v "+name, &ExecOptions{Timeout: 20 * time.Second})
	if err != nil {
		return err
	}
	if res.Code != 0 || strings.TrimSpace(res.Stdout) == "" {
		return fmt.Errorf("缺少命令：%s", name)
	}
	return nil
}

// EnsureDir 递归创建目录（已存在不报错）。
func (p *Pool) EnsureDir(server Server, dir string) error {
	sc, err := p.sftp(server)
	if err != nil {
		return fmt.Errorf("创建目录失败：%v", err)
	}
	defer sc.Close()
	if err := sc.MkdirAll(dir); err != nil {
		return fmt.Errorf("创建目录失败：%v", err)
	}
	return nil
}

func commonDir(a, b string) string {
	if a == b {
		return a
	}
	as := strings.Split(strings.Trim(a, "/"), "/")
	bs := strings.Split(strings.Trim(b, "/"), "/")
	i := 0
	for i < len(as) && i < len(bs) && as[i] == bs[i] {
		i++
	}
	if i == 0 {
		return "/"
	}
	return "/" + strings.Join(as[:i], "/")
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "；")
}

// SafeRelPath 校验文件夹上传时的相对路径（a/b/c.txt）。
func SafeRelPath(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", invalidf("缺少文件相对路径")
	}
	if len(rel) > 1024 {
		return "", invalidf("文件相对路径过长")
	}
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return "", invalidf("文件相对路径不能是绝对路径")
	}
	clean := path.Clean(rel)
	if clean == "." || strings.HasPrefix(clean, "../") || clean == ".." {
		return "", invalidf("文件相对路径不合法")
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", invalidf("文件相对路径不合法")
		}
		if len(seg) > 255 {
			return "", invalidf("文件名过长：%s", seg)
		}
	}
	return clean, nil
}
