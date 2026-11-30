package ego

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const orphanPIDFile = "aru-ego.pid"

func (a *Adapter) cleanupSlot(i int, leaseID string) error {
	a.mu.Lock()
	inst := a.current
	if inst == nil {
		a.mu.Unlock()
		return nil
	}
	if holder := a.slots[i].leaseID; holder != "" && holder != leaseID {
		a.mu.Unlock()
		return proto.NewError(proto.LEASE_EXPIRED, "ego instance belongs to another lease")
	}
	if inst.closing != nil {
		a.mu.Unlock()
		<-inst.closing
		return inst.closeErr
	}
	if a.slotCount() > 1 {
		a.mu.Unlock()
		select {
		case <-inst.tree.Done():
		default:
			if err := a.finishLeaseSpaces(leaseID); err != nil {
				return err
			}
		}
		a.mu.Lock()
		if inst.closing != nil {
			a.mu.Unlock()
			<-inst.closing
			return inst.closeErr
		}
		if holder := a.slots[i].leaseID; holder != "" && holder != leaseID {
			a.mu.Unlock()
			return proto.NewError(proto.LEASE_EXPIRED, "ego instance belongs to another lease")
		}
		select {
		case <-inst.tree.Done():
			a.mu.Unlock()
			return inst.awaitMonitoredClose()
		default:
		}
		a.slots[i].leaseID = ""
		for j := range a.slots {
			if a.slots[j].leaseID != "" {
				a.mu.Unlock()
				return nil
			}
		}
	}
	// The last-holder check and retirement are atomic with respect to grants.
	inst.closing = make(chan struct{})
	a.mu.Unlock()
	return a.completeClose(inst, a.closeBrowser(inst, i, leaseID))
}

// Let the monitor snapshot holders before treating an observed exit as planned.
func (inst *instance) awaitMonitoredClose() error {
	<-inst.done
	<-inst.closing
	return inst.closeErr
}

func (a *Adapter) closeBrowser(inst *instance, i int, leaseID string) error {
	cli, err := a.cliPath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	cmd := exec.CommandContext(ctx, cli, "--ego-server-name=aru-"+a.cfg.Profile.Name, "nodejs")
	cmd.WaitDelay = cliWaitDelay
	cmd.Stdin = strings.NewReader("const t=await taskSpace(\"aru-close\");await t.cdp(\"Browser.close\",{})\n")
	closeErr := cmd.Run()
	cancel()
	timer := time.NewTimer(closeTimeout)
	defer timer.Stop()
	select {
	case <-inst.tree.Done():
	case <-timer.C:
	}
	if err := a.closeTree(inst); err != nil {
		return err
	}
	a.releaseLease(i, leaseID)
	if closeErr != nil {
		proto.Log("-", leaseID, "-", "ego Browser.close CLI failed; process tree was confirmed exited")
	}
	return nil
}

func (a *Adapter) closeTree(inst *instance) error {
	if err := inst.tree.Close(); err != nil {
		return err
	}
	<-inst.done
	return nil
}

// Only the owner of the closing transition may publish its result. Remove the
// old PID record before allowing another startup to write the replacement.
func (a *Adapter) completeClose(inst *instance, err error) error {
	if err == nil {
		err = os.Remove(filepath.Join(inst.dir, orphanPIDFile))
		if os.IsNotExist(err) {
			err = nil
		}
	}
	a.mu.Lock()
	inst.closeErr = err
	if err == nil {
		a.current = nil
	}
	close(inst.closing)
	a.mu.Unlock()
	return err
}
