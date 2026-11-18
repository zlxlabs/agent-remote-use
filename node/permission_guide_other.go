//go:build !darwin

package node

import "context"

// 非 darwin 不做授权引导（Windows / Linux 授权不在本卡范围）。
func (n *Node) maybeStartPermissionGuide(_ context.Context) {}

func (n *Node) maybeRequestPermissionGuide(_ context.Context) {}
