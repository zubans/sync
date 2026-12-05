//go:build !linux && !darwin

package v6

import "errors"

func LockState(dir string) (func(), error) {
	return nil, errors.New("блокировка клиента поддерживается на Linux/macOS")
}
