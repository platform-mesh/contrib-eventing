/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package sci

import "crypto/x509"

func SetRootCAs(a *AuditLog, p *x509.CertPool) { a.rootCAs = p }
