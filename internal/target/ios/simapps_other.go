//go:build !darwin

package ios

func simulatorJobs(string) (string, bool) { return "", false }
