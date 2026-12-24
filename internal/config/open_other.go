//go:build !unix

package config

import "os"

func openSecretReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY, 0)
}
