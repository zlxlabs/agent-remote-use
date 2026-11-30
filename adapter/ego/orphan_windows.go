//go:build windows

package ego

func recordOrphanIdentity(string, int) error { return nil }
func recoverOrphanProcess(string) error      { return nil }
