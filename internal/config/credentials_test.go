/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadCredentials(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(dir+"/client_id", []byte("reader\n"), 0o600))
	require.NoError(t, os.WriteFile(dir+"/client_secret", []byte("s3cret\n"), 0o600))
	id, secret, err := ReadCredentials(dir+"/client_id", dir+"/client_secret")
	require.NoError(t, err)
	assert.Equal(t, []string{"reader", "s3cret"}, []string{id, secret})
	_, _, err = ReadCredentials(dir+"/client_id", dir+"/missing")
	assert.Error(t, err)
}
