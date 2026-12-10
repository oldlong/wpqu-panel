package plugins

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func newLocalManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(t.TempDir())
	m.Base = "http://127.0.0.1:1" // 私有包不碰网络，指个死地址防止误连
	return m
}

const localManifest = `{
  "id": "hello-private",
  "name": {"zh-CN": "私有示例", "en": "Private demo"},
  "summary": {"zh-CN": "私有包", "en": "Private package"},
  "version": "1.2.0",
  "category": "ops",
  "tier": "free",
  "install": {
    "steps": [{"title": {"zh-CN": "安装"}, "file": "scripts/install.sh"}],
    "uninstall": [{"title": {"zh-CN": "卸载"}, "file": "scripts/uninstall.sh"}],
    "params": [{"key": "mode", "label": {"zh-CN": "模式"}}]
  },
  "package": {"url": "/plugins/hello-private/1.2.0.zip"}
}`

func localZip(t *testing.T, prefix string) []byte {
	t.Helper()
	return makeZip(t, map[string]string{
		prefix + "plugin.json":          localManifest,
		prefix + "scripts/install.sh":   "#!/usr/bin/env bash\r\nset -euo pipefail\r\necho hi\r\n",
		prefix + "scripts/uninstall.sh": "#!/usr/bin/env bash\r\nset -euo pipefail\r\necho bye\r\n",
	})
}

func TestUploadAndEnsureLocal(t *testing.T) {
	m := newLocalManager(t)

	info, err := m.Upload(localZip(t, ""))
	if err != nil {
		t.Fatalf("上传失败：%v", err)
	}
	if info.ID != "hello-private" || info.Version != "1.2.0" {
		t.Fatalf("返回信息不对：%+v", info)
	}
	if info.Refreshed {
		t.Fatal("还没解压过，不该报已刷新")
	}

	// 清单里能看到，并且标了 local
	locals := m.Locals()
	if len(locals) != 1 || !locals[0].Local {
		t.Fatalf("私有包没进清单：%+v", locals)
	}
	if locals[0].Package.URL != "local:hello-private" {
		t.Fatalf("包地址应标记为 local:，实际 %q", locals[0].Package.URL)
	}

	// Find 能定位到它（不走网络）
	mf, err := m.Find("hello-private")
	if err != nil || mf.Version != "1.2.0" || !mf.Local {
		t.Fatalf("Find 失败：%+v %v", mf, err)
	}

	// Ensure 解压，脚本 CRLF 已转 LF、带可执行位
	dir, err := m.Ensure(*mf)
	if err != nil {
		t.Fatalf("解压失败：%v", err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "scripts/install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "\r\n") {
		t.Fatal("脚本里的 CRLF 没被转成 LF")
	}
	st, err := os.Stat(filepath.Join(dir, "scripts/install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// Windows 上 chmod 是模拟的，权限位要在包内看才有意义
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("install.sh 没有可执行位：%v", st.Mode())
	}
	zr, err := zip.OpenReader(filepath.Join(m.pkgDir(), "hello-private", "1.2.0.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == "scripts/install.sh" && f.Mode().Perm()&0o100 == 0 {
			t.Fatalf("包内 install.sh 没有可执行位：%v", f.Mode())
		}
	}
	if m.Installed()["hello-private"].Version != "1.2.0" {
		t.Fatal("安装记录没写上")
	}
}

func TestUploadNestedFolder(t *testing.T) {
	m := newLocalManager(t)
	// 整个插件目录被压缩，包里多一层 hello-private/
	if _, err := m.Upload(localZip(t, "hello-private/")); err != nil {
		t.Fatalf("套一层文件夹应该能自动识别：%v", err)
	}
	mf, err := m.Find("hello-private")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := m.Ensure(*mf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugin.json")); err != nil {
		t.Fatalf("外层目录没被剥掉：%v", err)
	}
}

func TestUploadRejects(t *testing.T) {
	cases := []struct {
		name string
		pkg  []byte
		want string
	}{
		{"不是 zip", []byte("hello"), "不是 zip 文件"},
		{"没有 plugin.json", makeZip(t, map[string]string{"scripts/install.sh": "#!/bin/sh\n"}), "找不到 plugin.json"},
		{"清单坏 JSON", makeZip(t, map[string]string{"plugin.json": "{oops"}), "不是合法 JSON"},
		{"id 不合法", makeZip(t, map[string]string{
			"plugin.json": `{"id":"Bad_ID","name":{"zh-CN":"x"},"version":"1.0.0","install":{"steps":[{"file":"a.sh"}]}}`,
			"a.sh":        "#!/bin/sh\n",
		}), "id「Bad_ID」不合法"},
		{"缺 version", makeZip(t, map[string]string{
			"plugin.json": `{"id":"ok-id","name":{"zh-CN":"x"},"install":{"steps":[{"file":"a.sh"}]}}`,
			"a.sh":        "#!/bin/sh\n",
		}), "缺少 version"},
		{"既没 install 也没 ui", makeZip(t, map[string]string{
			"plugin.json": `{"id":"ok-id","name":{"zh-CN":"x"},"version":"1.0.0"}`,
		}), "不是可安装的插件"},
		{"脚本没打进包", makeZip(t, map[string]string{
			"plugin.json": `{"id":"ok-id","name":{"zh-CN":"x"},"version":"1.0.0","install":{"steps":[{"file":"scripts/install.sh"}]}}`,
		}), "引用的脚本不在包里"},
		{"脚本是空文件", makeZip(t, map[string]string{
			"plugin.json": `{"id":"ok-id","name":{"zh-CN":"x"},"version":"1.0.0","install":{"steps":[{"file":"a.sh"}]}}`,
			"a.sh":        "",
		}), "空文件"},
		{"ui.entry 不存在", makeZip(t, map[string]string{
			"plugin.json": `{"id":"ok-id","name":{"zh-CN":"x"},"version":"1.0.0","ui":{"entry":"ui/panel.js"}}`,
		}), "ui.entry 指向的文件不在包里"},
		{"路径穿越", makeZip(t, map[string]string{
			"plugin.json":   `{"id":"ok-id","name":{"zh-CN":"x"},"version":"1.0.0","install":{"steps":[{"file":"a.sh"}]}}`,
			"a.sh":          "#!/bin/sh\n",
			"../../../evil": "x",
		}), "非法路径"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newLocalManager(t)
			_, err := m.Upload(c.pkg)
			if err == nil {
				t.Fatal("应该被拒绝，实际通过了")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误文案应包含 %q，实际 %q", c.want, err.Error())
			}
			// 失败不能留下包
			if len(m.Locals()) != 0 {
				t.Fatal("失败的导入留下了清单条目")
			}
		})
	}
}

func TestUploadReplacesVersion(t *testing.T) {
	m := newLocalManager(t)
	if _, err := m.Upload(localZip(t, "")); err != nil {
		t.Fatal(err)
	}
	// 同 id 换版本、换内容
	next := makeZip(t, map[string]string{
		"plugin.json": `{"id":"hello-private","name":{"zh-CN":"私有示例"},"version":"2.0.0",
			"install":{"steps":[{"file":"scripts/install.sh"}]}}`,
		"scripts/install.sh": "#!/usr/bin/env bash\nset -e\necho v2\n",
	})
	if _, err := m.Upload(next); err != nil {
		t.Fatal(err)
	}
	locals := m.Locals()
	if len(locals) != 1 || locals[0].Version != "2.0.0" {
		t.Fatalf("同 id 应只留最新一份：%+v", locals)
	}
	// 旧版本的 zip 文件要清掉
	entries, _ := os.ReadDir(filepath.Join(m.pkgDir(), "hello-private"))
	if len(entries) != 1 || entries[0].Name() != "2.0.0.zip" {
		t.Fatalf("旧包没清掉：%v", entries)
	}
}

func TestRemoveLocal(t *testing.T) {
	m := newLocalManager(t)
	if _, err := m.Upload(localZip(t, "")); err != nil {
		t.Fatal(err)
	}
	mf, _ := m.Find("hello-private")
	if _, err := m.Ensure(*mf); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveLocal("hello-private"); err != nil {
		t.Fatal(err)
	}
	if len(m.Locals()) != 0 {
		t.Fatal("清单里还留着")
	}
	if m.IsInstalled("hello-private") {
		t.Fatal("已解压目录没删")
	}
	if _, ok := m.Installed()["hello-private"]; ok {
		t.Fatal("安装记录没删")
	}
	if err := m.RemoveLocal("hello-private"); err == nil {
		t.Fatal("删第二次应该报错")
	}
}

// 私有包不该把包内的 package 字段（官方地址）带进来
func TestUploadStripsPackageURL(t *testing.T) {
	m := newLocalManager(t)
	if _, err := m.Upload(localZip(t, "")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(m.pkgIndex())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(`/plugins/hello-private/1.2.0.zip`)) {
		t.Fatal("清单里不该保留官方的 package.url")
	}
	zr, err := zip.NewReader(bytes.NewReader(localZip(t, "")), int64(len(localZip(t, ""))))
	if err != nil || len(zr.File) == 0 {
		t.Fatal("构造的测试包有问题")
	}
}
