package fs

import "strings"

// windowsParentPath 返回 GetFinalPathNameByHandle（FILE_NAME_NORMALIZED|
// VOLUME_NAME_DOS）产出的规范化路径（`\\?\C:\...` 或
// `\\?\UNC\server\share\...`）的父路径。
//
// 盘符卷根（`\\?\C:\`）与 UNC 共享根（`\\?\UNC\server\share`）没有父组件，
// 原样返回；上层 dirInDataDir 用 os.SameFile(nextInfo, info) 判出走到顶层
// 并终止遍历。非预期形状同样原样返回，避免把畸形路径交给 CreateFile，
// 并让上层按同一判据安全终止。
func windowsParentPath(finalPath string) string {
	const dosPrefix = `\\?\`
	const uncPrefix = dosPrefix + `UNC\`
	p := strings.TrimSuffix(finalPath, `\`)
	if rest, ok := strings.CutPrefix(p, uncPrefix); ok {
		// rest 形如 "server\share[\dir...]"；共享根必须完整保留
		// "server\share" 两段。
		i := strings.LastIndexByte(rest, '\\')
		if i < 0 || !strings.ContainsRune(rest[:i], '\\') {
			return finalPath
		}
		return uncPrefix + rest[:i]
	}
	if rest, ok := strings.CutPrefix(p, dosPrefix); ok {
		if len(rest) < 2 || rest[1] != ':' {
			return finalPath
		}
		body := rest[2:]
		switch i := strings.LastIndexByte(body, '\\'); {
		case len(body) == 0:
			// 盘符卷根（`\\?\C:\` 去尾反斜杠后剩 "C:"）。
			return finalPath
		case i == 0:
			// 一级子目录（"C:\a"）→ "C:\"。
			return dosPrefix + rest[:2] + `\`
		default:
			return dosPrefix + rest[:2] + body[:i]
		}
	}
	return finalPath
}
