package sshc

import "testing"

func TestArchiveKind(t *testing.T) {
	cases := map[string]string{
		"a.zip":         "zip",
		"A.ZIP":         "zip",
		"a.tar.gz":      "tar.gz",
		"a.tgz":         "tar.gz",
		"a.tar.bz2":     "tar.bz2",
		"a.tbz2":        "tar.bz2",
		"a.tar.xz":      "tar.xz",
		"a.txz":         "tar.xz",
		"a.tar":         "tar",
		"a.gz":          "gz",
		"a.log.gz":      "gz",
		"a.xz":          "xz",
		"a.txt":         "",
		"a.7z":          "",
		"a.rar":         "",
		"noext":         "",
		"dir/with/a.gz": "gz",
	}
	for name, want := range cases {
		if got := ArchiveKind(name); got != want {
			t.Errorf("ArchiveKind(%q) = %q，期望 %q", name, got, want)
		}
	}
}

func TestCommonDir(t *testing.T) {
	cases := []struct{ a, b, want string }{
		{"/var/www", "/var/www", "/var/www"},
		{"/var/www/a", "/var/www/b", "/var/www"},
		{"/var/www", "/etc/nginx", "/"},
		{"/a/b/c", "/a/b", "/a/b"},
		{"/", "/a", "/"},
	}
	for _, c := range cases {
		if got := commonDir(c.a, c.b); got != c.want {
			t.Errorf("commonDir(%q,%q) = %q，期望 %q", c.a, c.b, got, c.want)
		}
	}
}

func TestSafeRelPath(t *testing.T) {
	ok := map[string]string{
		"theme/style.css":        "theme/style.css",
		"theme/inc/a.php":        "theme/inc/a.php",
		"a.txt":                  "a.txt",
		"中文目录/文件.txt":            "中文目录/文件.txt",
		"a//b.txt":               "a/b.txt",
		"a/./b.txt":              "a/b.txt",
		"deep/er/and/deeper.txt": "deep/er/and/deeper.txt",
	}
	for in, want := range ok {
		got, err := SafeRelPath(in)
		if err != nil {
			t.Fatalf("SafeRelPath(%q) 报错：%v", in, err)
		}
		if got != want {
			t.Errorf("SafeRelPath(%q) = %q，期望 %q", in, got, want)
		}
	}
	bad := []string{
		"", "/etc/passwd", "../x", "a/../../b", "..", "./..",
		`a\b.txt`, "a/../../../etc/cron.d/x",
	}
	for _, in := range bad {
		if got, err := SafeRelPath(in); err == nil {
			t.Errorf("SafeRelPath(%q) 应该被拒绝，却返回 %q", in, got)
		}
	}
}
