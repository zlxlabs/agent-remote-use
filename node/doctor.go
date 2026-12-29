package node

import (
	"runtime"
	"strings"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type DoctorReport struct {
	OK                 bool     `json:"ok"`
	DesktopPath        string   `json:"desktop_path"`
	DesktopSource      string   `json:"desktop_source"`
	Platform           string   `json:"platform"`
	SessionID          uint32   `json:"session_id"`
	InteractiveSession bool     `json:"interactive_session"`
	DeviceStatus       string   `json:"device_status"`
	Permission         string   `json:"permission"`
	ScreenLock         string   `json:"screen_lock"`
	ScreenLockNote     string   `json:"screen_lock_note"`
	Notes              []string `json:"notes,omitempty"`
	Fixes              []string `json:"fixes"`
}

func Doctor(desktopBin string) (*DoctorReport, error) {
	a := desktop.New(desktop.Config{Bin: desktopBin})
	path, resolveErr := a.ResolveBin()
	locked, lockErr := currentLocked()
	p := defaultProbe(a)
	p.Locked = func() (bool, error) { return locked, lockErr }
	snap := p.Evaluate()
	var notes []string
	var healthErr error
	if resolveErr == nil && snap.Status == proto.DeviceOnline {
		var note string
		note, healthErr = a.DoctorHealth()
		if note != "" {
			notes = append(notes, note)
		}
	}
	supported := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	screenLock, screenLockNote := "unlocked", "/usr/sbin/ioreg -n Root -d1 -a 的 IOConsoleLocked 实时检测"
	if runtime.GOOS == "windows" {
		screenLockNote = "WTSQuerySessionInformationW(WTSSessionInfoEx)：Active 且 SessionFlags=0 判锁屏"
	} else if !supported {
		screenLock, screenLockNote = "unsupported", "当前平台不检测锁屏状态"
	}
	if supported && lockErr != nil {
		screenLock, screenLockNote = "unknown", screenLockNote+"失败："+lockErr.Error()
	} else if supported && locked {
		screenLock = "locked"
	}
	rep := &DoctorReport{
		DesktopPath:        path,
		Platform:           runtime.GOOS,
		SessionID:          snap.SessionID,
		InteractiveSession: !snap.SessionUnavailable,
		DeviceStatus:       snap.Status,
		Permission:         "ok",
		ScreenLock:         screenLock,
		ScreenLockNote:     screenLockNote,
		Notes:              notes,
	}
	if resolveErr != nil {
		rep.OK = false
		rep.Permission = "unknown"
		rep.Fixes = append(rep.Fixes, resolveErr.Error())
		return rep, nil
	}
	if snap.Status != proto.DeviceOnline || healthErr != nil {
		rep.Permission = snap.Status
		reason := snap.Reason
		if healthErr != nil {
			rep.Permission = proto.DevicePermissionMissing
			if proto.Is(healthErr, proto.TOOL_UNAVAILABLE) {
				rep.Permission = proto.DeviceToolUnavailable
			}
			reason = healthErr.Error()
		}
		if rep.Permission == proto.DevicePermissionMissing && strings.Contains(reason, "authorization does not match") {
			rep.Fixes = append(rep.Fixes, "authorization does not match the current program; the privacy toggle may show enabled while remaining ineffective; grant accessibility and screen recording to aru-node (the TCC responsible process; agent-desktop runs as its subprocess and inherits the grant), see docs/deploy.md")
		} else if rep.Permission == proto.DeviceToolUnavailable && strings.Contains(reason, "upstream temporary accessibility surface read failure") {
			rep.Fixes = append(rep.Fixes, "agent-desktop had a temporary upstream accessibility surface read failure; wait for the application to finish updating its accessibility surfaces and let the next health check run (do not reauthorize)")
		} else if rep.Permission == proto.DeviceToolUnavailable {
			rep.Fixes = append(rep.Fixes, "check agent-desktop availability ("+reason+")")
		} else if reason != "" {
			rep.Fixes = append(rep.Fixes, "grant accessibility and screen recording to aru-node (the TCC responsible process); agent-desktop ("+path+") runs as its subprocess and inherits the grant ("+reason+")")
		} else {
			rep.Fixes = append(rep.Fixes, "grant accessibility and screen recording to aru-node (the TCC responsible process); agent-desktop ("+path+") runs as its subprocess and inherits the grant")
		}
		return rep, nil
	}
	rep.OK = true
	return rep, nil
}
