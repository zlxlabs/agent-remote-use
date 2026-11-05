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
	Fixes              []string `json:"fixes"`
}

func Doctor(desktopBin string) (*DoctorReport, error) {
	a := desktop.New(desktop.Config{Bin: desktopBin})
	path, _ := a.ResolveBin()
	p := defaultProbe(a)
	if desktopBin != "" || path != "" {
		p.DesktopHealth = a.Health
	}
	p.GOOS = runtime.GOOS
	snap := p.Evaluate()
	rep := &DoctorReport{
		DesktopPath:        path,
		Platform:           runtime.GOOS,
		SessionID:          snap.SessionID,
		InteractiveSession: !(runtime.GOOS == "windows" && snap.SessionID == 0),
		DeviceStatus:       snap.Status,
		Permission:         "ok",
		ScreenLock:         "unverified",
		ScreenLockNote:     "未实测：真实平台锁屏检测方法留到 E-T5",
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
		if snap.Reason != "" {
			rep.Fixes = append(rep.Fixes, "grant accessibility and screen recording to "+path+" ("+snap.Reason+")")
		} else {
			rep.Fixes = append(rep.Fixes, "grant accessibility and screen recording to "+path)
		}
		return rep, nil
	}
	rep.OK = true
	return rep, nil
}
