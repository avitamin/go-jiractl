//go:build !linux

package changeauth

import "errors"

func (osSecureLoader) ReadRootFile(string) ([]byte, error) {
	return nil, errors.New("write policy is supported only on Linux/WSL")
}

func readPrivateKey(string) ([]byte, error) {
	return nil, errors.New("write approval is supported only on Linux/WSL")
}
