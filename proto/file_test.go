package proto

import (
	"encoding/json"
	"testing"
)

func TestParseFileRefs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		ids   []string
		array bool
		valid bool
	}{
		{name: "string", raw: `"aru-file:f_a"`, ids: []string{"f_a"}, valid: true},
		{name: "single array", raw: `["aru-file:f_a"]`, ids: []string{"f_a"}, array: true, valid: true},
		{name: "multi array", raw: `["aru-file:f_a","aru-file:f_b"]`, ids: []string{"f_a", "f_b"}, array: true, valid: true},
		{name: "literal path array", raw: `["aru-file:f_a","/tmp/a"]`},
		{name: "empty array", raw: `[]`},
		{name: "non-string element", raw: `["aru-file:f_a",3]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseFileRefs(json.RawMessage(tc.raw))
			if ok != tc.valid || got.Array != tc.array || len(got.IDs) != len(tc.ids) {
				t.Fatalf("ParseFileRefs(%s)=%+v,%t want ids=%v array=%t valid=%t", tc.raw, got, ok, tc.ids, tc.array, tc.valid)
			}
			for i := range tc.ids {
				if got.IDs[i] != tc.ids[i] {
					t.Fatalf("ParseFileRefs(%s) ids=%v want %v", tc.raw, got.IDs, tc.ids)
				}
			}
		})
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
