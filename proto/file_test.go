package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseFileRefs(t *testing.T) {
	for _, tc := range []struct {
		raw, ids  string
		array, ok bool
	}{
		{`"aru-file:f_a"`, "f_a", false, true},
		{`["aru-file:f_a"]`, "f_a", true, true},
		{`["aru-file:f_a","aru-file:f_b"]`, "f_a,f_b", true, true},
		{`["aru-file:f_a","/tmp/a"]`, "", false, false},
		{`[]`, "", false, false},
		{`["aru-file:f_a",3]`, "", false, false},
	} {
		got, ok := ParseFileRefs(json.RawMessage(tc.raw))
		if ok != tc.ok || got.Array != tc.array || strings.Join(got.IDs, ",") != tc.ids {
			t.Fatalf("ParseFileRefs(%s)=%+v,%t want ids=%q array=%t valid=%t", tc.raw, got, ok, tc.ids, tc.array, tc.ok)
		}
	}
}

func TestValidFileName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"app.zip", true},
		{"截图 2026-11-05.png", true},
		{"a.b.c.tar.gz", true},
		{"", false},
		{".", false},
		{"..", false},
		{"../evil", false}, // 反例 10：带 ../ 的上传被拒绝
		{"a/b", false},     // 路径分隔符
		{`a\b`, false},     // Windows 分隔符
		{"a:b", false},     // Windows 非法字符
		{"a*b", false},
		{"a?b", false},
		{"a|b", false},
		{"a<b", false},
		{"a\"b", false},
		{"a\x01b", false}, // 控制字符
		{"a\x7fb", false},
		{"CON", false},     // Windows 保留名
		{"con.txt", false}, // 保留名带扩展名
		{"LPT9", false},
		{"content.txt", true}, // CON 前缀但不是保留名
	}
	for _, c := range cases {
		if got := ValidFileName(c.name); got != c.want {
			t.Errorf("ValidFileName(%q)=%v want %v", c.name, got, c.want)
		}
	}
}

func TestParseFileRef(t *testing.T) {
	id, ok := ParseFileRef("aru-file:f_abc123")
	if !ok || id != "f_abc123" {
		t.Fatalf("got %q %v", id, ok)
	}
	if _, ok := ParseFileRef("aru-file:"); ok {
		t.Fatal("empty id accepted")
	}
	if _, ok := ParseFileRef("/tmp/app.zip"); ok {
		t.Fatal("literal path accepted")
	}
	if _, ok := ParseFileRef("file:f_abc"); ok {
		t.Fatal("wrong prefix accepted")
	}
}
