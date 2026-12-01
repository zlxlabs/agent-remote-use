//go:build windows

package ego

func recordOrphanIdentity(string, int, Internal) error { return nil }

// Windows uses a Job Object, not a PID record. Clear any leftover marker
// that a previous close could not remove before starting the next job.
func recoverOrphanProcess(dir string, _ Internal) error {
	return labelPIDFileError(removeOrphanPIDFile(dir))
}
