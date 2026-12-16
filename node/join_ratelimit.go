package node

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type joinCollectResume struct {
	Addr       string
	SessionKey string
}

// redeem 是一次性的；兑换后立即保存会话，供下一次显式 join 继续 collect。
// 会话绑定邀请与兑换选项，不保存邀请明文。
func joinPairing(opts JoinOptions, interval, deadline time.Duration) (addr, device, token string, err error) {
	binding, err := json.Marshal([]any{opts.PairingID, opts.Secret, opts.Pin, opts.DeviceName, opts.Platform, opts.Offered})
	if err != nil {
		return "", "", "", err
	}
	path := filepath.Join(opts.DataDir, fmt.Sprintf(".join-collect-%x", sha256.Sum256(binding)))
	saved, err := os.ReadFile(path)
	resuming := err == nil
	var resume joinCollectResume
	switch {
	case resuming:
		blob, err := decodeNodeTokenBlob(tokenProtector, saved)
		if err != nil {
			return "", "", "", fmt.Errorf("read join session: %w", err)
		}
		if err := json.Unmarshal([]byte(blob), &resume); err != nil || resume.SessionKey == "" || !slices.Contains(opts.Addrs, resume.Addr) {
			return "", "", "", errors.New("invalid saved join session")
		}
		joinPrintf(opts.Out, "正在用已保存的会话继续领取；若网关此前已签发令牌，本次会换发新令牌并使上一个失效。\n")
		joinPrintf(opts.Out, "继续等待控制端批准（经 %s）……\n", resume.Addr)
	case os.IsNotExist(err):
		resume.SessionKey = opts.SessionKey
		if resume.SessionKey == "" {
			var b [32]byte
			if _, err := rand.Read(b[:]); err != nil {
				return "", "", "", err
			}
			resume.SessionKey = hex.EncodeToString(b[:])
		}
		resume.Addr, err = redeemAcrossAddrs(opts, resume.SessionKey)
		if err != nil {
			return "", "", "", err
		}
		if err := saveJoinCollectResume(path, resume); err != nil {
			return "", "", "", fmt.Errorf("邀请已兑换但保存会话失败，需要新邀请: %w", err)
		}
		joinPrintf(opts.Out, "兑换成功（经 %s）。等待控制端批准……\n", resume.Addr)
	default:
		return "", "", "", err
	}

	device, token, err = collectLoop(opts, resume.Addr, resume.SessionKey, interval, deadline)
	if err == nil || proto.Is(err, proto.PAIRING_REJECTED) {
		if removeErr := os.Remove(path); removeErr != nil {
			return "", "", "", errors.Join(err, fmt.Errorf("remove join session: %w", removeErr))
		}
	}
	if proto.Is(err, proto.PAIRING_REJECTED) {
		return "", "", "", fmt.Errorf("网关拒绝配对，需要新邀请；若设备名已被占用，请在控制端执行 aru admin device remove --name <设备名>: %w", err)
	}
	if err != nil {
		var pe *proto.Error
		if !errors.As(err, &pe) {
			return "", "", "", fmt.Errorf("join-collect-unknown: 会话已保留，重新运行同一条命令可继续；若网关此前已签发令牌，继续领取会换发新令牌并使上一次令牌失效: %w", err)
		}
		return "", "", "", proto.NewError(pe.Code, "collect failed; session retained")
	}

	return resume.Addr, device, token, err
}

func saveJoinCollectResume(path string, resume joinCollectResume) error {
	raw, err := json.Marshal(resume)
	if err != nil {
		return err
	}
	blob, err := tokenProtector.Encrypt(string(raw))
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".join-collect-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.WriteString(blob)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
