package node

import (
	"runtime"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type DoctorReport struct {
	OK                 bool     `json:"ok"`
	DesktopPath        string   `json:"desktop_path"`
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
	path, _ := a.ResolveBin()
	p := defaultProbe(a)
	var notes []string
	if desktopBin != "" || path != "" {
		p.DesktopHealth = func() error {
			note, err := a.DoctorHealth()
			if note != "" {
				notes = append(notes, note)
			}
			return err
		}
	}
	snap := p.Evaluate()
	rep := &DoctorReport{
		DesktopPath:        path,
		Platform:           runtime.GOOS,
		SessionID:          snap.SessionID,
		InteractiveSession: !snap.SessionUnavailable,
		DeviceStatus:       snap.Status,
		Permission:         "ok",
		ScreenLock:         "unverified",
		ScreenLockNote:     "未实测：真实平台锁屏检测方法留到 E-T5",
		Notes:              notes,
	}
	if path == "" {
		rep.OK = false
		rep.DeviceStatus = proto.DevicePermissionMissing
		rep.Permission = proto.DevicePermissionMissing
		rep.Fixes = append(rep.Fixes, "install agent-desktop next to aru as bin/"+desktop.BinaryName(runtime.GOOS))
		return rep, nil
	}
	if snap.Status != proto.DeviceOnline {
		rep.OK = false
		rep.Permission = snap.Status
		if snap.Status == proto.DeviceToolUnavailable {
			rep.Fixes = append(rep.Fixes, "check agent-desktop availability ("+snap.Reason+")")
		} else if snap.Reason != "" {
			rep.Fixes = append(rep.Fixes, "grant accessibility and screen recording to "+path+" ("+snap.Reason+")")
		} else {
			rep.Fixes = append(rep.Fixes, "grant accessibility and screen recording to "+path)
		}
		return rep, nil
	}
	rep.OK = true
	return rep, nil
}
