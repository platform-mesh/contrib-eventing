/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package config

import (
	"os"
	"strings"
)

// ReadCredentials reads the client id and secret from the files of the mounted
// Secret.
func ReadCredentials(idFile, secretFile string) (id, secret string, err error) {
	b, err := os.ReadFile(idFile)
	if err != nil {
		return "", "", err
	}
	s, err := os.ReadFile(secretFile)
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(string(b)), strings.TrimSpace(string(s)), nil
}
