//go:build !(linux || darwin)

package vault

import "errors"

// Lock is not supported on this operating system.
func Lock(path string) (func(), error) {
	return nil, errors.New("vault: file locking is not supported on this operating system")
}
