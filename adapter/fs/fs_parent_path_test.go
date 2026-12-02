package fs

import "testing"

// windowsParentPath 决定 dirInDataDir 在 Windows 上每一步向上打开哪个目录；
// 卷根/共享根判错会越出物理层级或传畸形路径给 CreateFile，本测试变红。
// 对应卡面 fix-410-windows-parent-dir 行为验收：表驱动覆盖盘符深层路径、
// 盘符一级子目录、盘符卷根、UNC 深层路径、UNC 共享根与尾斜杠规范化。
func TestWindowsParentPath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"drive deep path", `\\?\C:\data\lease\a`, `\\?\C:\data\lease`},
		{"drive first-level child", `\\?\C:\data`, `\\?\C:\`},
		{"drive root", `\\?\C:\`, `\\?\C:\`},
		{"drive trailing backslash", `\\?\C:\data\lease\`, `\\?\C:\data`},
		{"unc deep path", `\\?\UNC\srv\share\data\lease`, `\\?\UNC\srv\share\data`},
		{"unc first-level child", `\\?\UNC\srv\share\data`, `\\?\UNC\srv\share`},
		{"unc share root with trailing backslash", `\\?\UNC\srv\share\`, `\\?\UNC\srv\share\`},
		{"unc share root", `\\?\UNC\srv\share`, `\\?\UNC\srv\share`},
		{"unc trailing backslash", `\\?\UNC\srv\share\data\`, `\\?\UNC\srv\share`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := windowsParentPath(tt.in); got != tt.want {
				t.Fatalf("windowsParentPath(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
