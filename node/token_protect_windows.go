//go:build windows

package node

import (
	"encoding/base64"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// dpapiProtector 用当前用户 DPAPI（CryptProtectData，用户作用域）保护节点
// 令牌：密文只有同机同用户能解，其他用户与裸拷走的文件都解不开。两次调用
// 都带 CRYPTPROTECT_UI_FORBIDDEN——节点跑在服务与会话两种上下文，绝不允许
// 弹窗。
type dpapiProtector struct{}

func (dpapiProtector) Encrypt(token string) (string, error) {
	in := bytesToDataBlob([]byte(token))
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return "", fmt.Errorf("dpapi protect failed: %w", err)
	}
	defer localFreeDataBlob(&out)
	return dpapiTokenPrefix + base64.StdEncoding.EncodeToString(dataBlobBytes(&out)), nil
}

func (dpapiProtector) Decrypt(payload string) (string, error) {
	cipher, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", fmt.Errorf("dpapi token payload is not valid base64: %w", err)
	}
	in := bytesToDataBlob(cipher)
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return "", fmt.Errorf("dpapi unprotect failed (was the token encrypted by another user or copied from another machine?): %w", err)
	}
	defer localFreeDataBlob(&out)
	return string(dataBlobBytes(&out)), nil
}

func newPlatformTokenProtector() nodeTokenProtector { return dpapiProtector{} }

func bytesToDataBlob(b []byte) windows.DataBlob {
	if len(b) == 0 {
		return windows.DataBlob{}
	}
	return windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
}

func dataBlobBytes(b *windows.DataBlob) []byte {
	if b.Size == 0 || b.Data == nil {
		return nil
	}
	return unsafe.Slice(b.Data, b.Size)
}

func localFreeDataBlob(b *windows.DataBlob) {
	if b.Data != nil {
		_, _ = windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(b.Data))))
	}
}
