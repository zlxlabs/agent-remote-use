package ego

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const orphanPIDFile = "aru-ego.pid"

func (a *Adapter) stopCanceledInstance(in Internal) error {
	if err := a.stopInstanceFor(in); err != nil {
		proto.Log(in.CallID, in.LeaseID, in.Device, fmt.Sprintf("ego_instance_termination_failed dispatch_id=%q error=%q", in.DispatchID, err.Error()))
		return proto.NewError(proto.TOOL_UNAVAILABLE, "ego instance termination failed")
	}
	return nil
}

func (a *Adapter) stopInstanceFor(in Internal) error {
	a.mu.Lock()
	inst := a.current
	a.mu.Unlock()
	if inst == nil {
		return nil
	}
	return a.stopSpecific(inst, in)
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
func (a *Adapter) completeClose(inst *instance, err error, in Internal) error {
	exited := err == nil
	if exited {
		err = removeOrphanPIDFile(inst.dir)
		if err != nil {
			proto.Log(in.CallID, in.LeaseID, in.Device, "ego_pid_file_remove_failed profile="+a.cfg.Profile.Name)
		}
	}
	a.mu.Lock()
	inst.closeErr = err
	if exited {
		a.current = nil
	}
	close(inst.closing)
	a.mu.Unlock()
	return err
}

// labelPIDFileError is only for results of operations on the PID file itself.
// Keep the operation and cause without exposing the local profile directory.
func labelPIDFileError(err error) error {
	if pathErr, ok := err.(*os.PathError); ok {
		return fmt.Errorf("%s %s: %w", pathErr.Op, orphanPIDFile, pathErr.Err)
	}
	return err
}

func removeOrphanPIDFile(dir string) error {
	err := os.Remove(filepath.Join(dir, orphanPIDFile))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
