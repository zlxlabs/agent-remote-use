package agentdevice

import (
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
)

const (
	phoneFailedOpenSession = "aru-probe-155-20261117141321"
	phoneTakeoverSession   = "aru-probe-155e-20261117T065145Z"
)

func phoneCleanupSteps(finalViews string) []fakeStep {
	return []fakeStep{
		{Dir: "64-close-after-open-fail", Map: map[string]string{phoneFailedOpenSession: leaseSess}},
		{Dir: "65-device-status-after-close", Map: map[string]string{phoneFailedOpenSession: leaseSess}},
		{Dir: "66-device-status-stale-after-close", Map: map[string]string{phoneFailedOpenSession: leaseSess}},
		{Dir: "83-open-no-app-same-session", Map: map[string]string{phoneTakeoverSession: leaseSess}},
		{Dir: "86-plain-close", Map: map[string]string{phoneTakeoverSession: leaseSess}},
		{Dir: finalViews + "/device-status", Map: map[string]string{phoneTakeoverSession: leaseSess}},
		{Dir: finalViews + "/device-status-stale", Map: map[string]string{phoneTakeoverSession: leaseSess}},
	}
}

func TestAndroidPhoneCleanupTakesOverAbandonedClaim(t *testing.T) {
	steps := append([]fakeStep{{Dir: "60-open-not-installed", Map: map[string]string{phoneFailedOpenSession: leaseSess}}}, phoneCleanupSteps("87-views-after-close")...)
	a := startAndroid(t, decl.ResourceAndroidPhone, androidPhoneTestdata, fakeSerial, []string{"*"}, steps)
	if _, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": "com.example.nonexistent"})); err == nil || !strings.Contains(err.Error(), "APP_NOT_INSTALLED") {
		t.Fatalf("initial open err=%v want recorded APP_NOT_INSTALLED", err)
	}
	if err := a.CleanupSession(leaseID, decl.ResourceAndroidPhone); err != nil {
		t.Fatalf("CleanupSession: %v", err)
	}
	caps := readCapture(t, a)
	want := [][]string{
		{"open", "com.example.nonexistent", "--timeout", androidOpenTimeout, "--session", leaseSess, "--serial", fakeSerial, "--platform", "android", "--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir},
		{"close", "--session", leaseSess, "--serial", fakeSerial, "--platform", "android", "--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir},
		{"device", "status", "--serial", fakeSerial, "--json"},
		{"device", "status", "--stale", "--serial", fakeSerial, "--json"},
		{"open", "--timeout", androidOpenTimeout, "--session", leaseSess, "--serial", fakeSerial, "--platform", "android", "--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir},
		{"close", "--session", leaseSess, "--serial", fakeSerial, "--platform", "android", "--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir},
		{"device", "status", "--serial", fakeSerial, "--json"},
		{"device", "status", "--stale", "--serial", fakeSerial, "--json"},
	}
	if len(caps) != len(want) {
		t.Fatalf("invocations=%d want %d", len(caps), len(want))
	}
	for i := range want {
		if !slices.Equal(caps[i].Argv, want[i]) {
			t.Errorf("call %d argv=%q want %q", i, caps[i].Argv, want[i])
		}
	}
}

func TestAndroidPhoneCleanupNoResidualDoesNotOpen(t *testing.T) {
	a := startAndroid(t, decl.ResourceAndroidPhone, androidPhoneTestdata, fakeSerial, []string{"*"}, []fakeStep{
		{Dir: "86-plain-close", Map: map[string]string{phoneTakeoverSession: leaseSess}},
		{Dir: "87-views-after-close/device-status", Map: map[string]string{phoneTakeoverSession: leaseSess}},
		{Dir: "87-views-after-close/device-status-stale", Map: map[string]string{phoneTakeoverSession: leaseSess}},
	})
	if err := a.CleanupSession(leaseID, decl.ResourceAndroidPhone); err != nil {
		t.Fatalf("CleanupSession: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 3 {
		t.Fatalf("invocations=%d want close and exactly two status views", len(caps))
	}
	if slices.Contains(caps[0].Argv, "open") || caps[0].Argv[0] != "close" {
		t.Fatalf("clean first pass must not issue takeover open: argv=%q", caps[0].Argv)
	}
}

func TestAndroidPhoneCleanupTakeoverFailureStops(t *testing.T) {
	for _, tc := range []struct {
		name      string
		takeover  fakeStep
		wantCalls int
		wantPart  string
	}{
		{
			name: "contender open DEVICE_IN_USE",
			takeover: fakeStep{Dir: "102b-open-no-app-contender", Map: map[string]string{
				"aru-probe-155e-b-contender-20261117T065145Z": leaseSess,
			}},
			wantCalls: 4,
			wantPart:  "DEVICE_IN_USE",
		},
		{
			name:      "open output unparsable",
			takeover:  fakeStep{Dir: "83-open-no-app-same-session", Map: map[string]string{phoneTakeoverSession: leaseSess}, Fault: "not-json"},
			wantCalls: 4,
			wantPart:  "open",
		},
		{
			name:      "second close output unparsable",
			takeover:  fakeStep{Dir: "83-open-no-app-same-session", Map: map[string]string{phoneTakeoverSession: leaseSess}},
			wantCalls: 5,
			wantPart:  "second close",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := phoneCleanupSteps("87-views-after-close")[:3]
			steps = append(steps, tc.takeover)
			if tc.wantPart == "second close" {
				steps = append(steps, fakeStep{Dir: "86-plain-close", Map: map[string]string{phoneTakeoverSession: leaseSess}, Fault: "not-json"})
			}
			a := startAndroid(t, decl.ResourceAndroidPhone, androidPhoneTestdata, fakeSerial, []string{"*"}, steps)
			err := a.CleanupSession(leaseID, decl.ResourceAndroidPhone)
			if err == nil || !strings.Contains(err.Error(), "agentdevice-cleanup-takeover-failed") || !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("err=%v want takeover failure containing %q", err, tc.wantPart)
			}
			if tc.name == "contender open DEVICE_IN_USE" && !strings.Contains(err.Error(), "agentdevice-cleanup-claim-remains") {
				t.Fatalf("err=%v must preserve agentdevice-cleanup-claim-remains", err)
			}
			caps := readCapture(t, a)
			if len(caps) != tc.wantCalls {
				t.Fatalf("invocations=%d want %d; calls after failed step must not run", len(caps), tc.wantCalls)
			}
		})
	}
}

func TestAndroidPhoneCleanupStillClaimAfterTakeoverStops(t *testing.T) {
	steps := phoneCleanupSteps("87-views-after-close")
	steps[5] = fakeStep{Dir: "65-device-status-after-close", Map: map[string]string{phoneFailedOpenSession: leaseSess}}
	steps[6] = fakeStep{Dir: "66-device-status-stale-after-close", Map: map[string]string{phoneFailedOpenSession: leaseSess}}
	a := startAndroid(t, decl.ResourceAndroidPhone, androidPhoneTestdata, fakeSerial, []string{"*"}, steps)
	err := a.CleanupSession(leaseID, decl.ResourceAndroidPhone)
	if err == nil || !strings.Contains(err.Error(), "agentdevice-cleanup-takeover-failed") || !strings.Contains(err.Error(), "agentdevice-cleanup-claim-remains") {
		t.Fatalf("err=%v want takeover failure and claim-remains detail", err)
	}
	if caps := readCapture(t, a); len(caps) != 7 {
		t.Fatalf("invocations=%d want exactly one takeover and two post-takeover views", len(caps))
	}
}
