//go:build !darwin

package scanner

// mountPoints is unread here, where no scratch root is read either.
func mountPoints() ([]string, error) { return nil, nil }
