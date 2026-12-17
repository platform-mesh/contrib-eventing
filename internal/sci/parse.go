/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package sci

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Login is a successful IAS login read from an audit log record.
type Login struct {
	// RecordID is the record's message_uuid.
	RecordID string
	Time     time.Time
	// UserAttribute is one of the Attr attributes, UserValue its value.
	UserAttribute string
	UserValue     string
}

// ParseLogin reads a successful IAS login from a record. ok is false for any
// other record, failed logins and records without readable message data
// included. A login it can't read is an error naming the record.
//
// Provisional, until sample records arrive: it follows the documented IAS
// audit keys as key="value" text in message.data (action="login",
// state="successful", the user in objectId), not a real record.
func ParseLogin(r Record) (Login, bool, error) {
	text, ok := messageText(r.Message)
	if !ok {
		return Login{}, false, nil
	}
	kv := keyValues(text)
	if kv["action"] != "login" {
		return Login{}, false, nil
	}
	fail := func(format string, args ...any) (Login, bool, error) {
		return Login{}, false, fmt.Errorf("IAS login record %q: "+format, append([]any{r.ID}, args...)...)
	}
	switch kv["state"] {
	case "successful":
	case "":
		return fail("no state")
	default:
		return Login{}, false, nil
	}
	if r.ID == "" {
		return fail("no message_uuid")
	}
	at, err := time.Parse(time.RFC3339Nano, r.Time)
	if err != nil {
		return fail("time %q: %v", r.Time, err)
	}
	attr := userAttribute(kv["objectId"])
	if attr == "" {
		return fail("objectId is no user UUID, user id or email")
	}
	return Login{RecordID: r.ID, Time: at, UserAttribute: attr, UserValue: kv["objectId"]}, true, nil
}

// messageText is the text in message.data. message and data may each be JSON
// in a string; data may hold JSON whose message is the text. Other services'
// records have no data.
func messageText(raw json.RawMessage) (string, bool) {
	var msg struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(unquote(raw), &msg); err != nil || len(msg.Data) == 0 {
		return "", false
	}
	data := string(unquote(msg.Data))
	var inner struct {
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(data), &inner) == nil && inner.Message != "" {
		return inner.Message, true
	}
	return data, true
}

// unquote returns the content of a JSON string, anything else as it is.
func unquote(raw json.RawMessage) []byte {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []byte(s)
	}
	return raw
}

var keyValueRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// keyValues reads key="value" pairs; the first of a key counts.
func keyValues(text string) map[string]string {
	kv := map[string]string{}
	for _, m := range keyValueRe.FindAllStringSubmatch(text, -1) {
		if _, ok := kv[m[1]]; !ok {
			kv[m[1]] = m[2]
		}
	}
	return kv
}

var (
	uuidRe   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	userIDRe = regexp.MustCompile(`^[A-Z][0-9]+$`)
)

// userAttribute tells by its form which attribute a user value is.
func userAttribute(v string) string {
	switch {
	case uuidRe.MatchString(v):
		return AttrUserUUID
	case userIDRe.MatchString(v):
		return AttrUserID
	case strings.Contains(v, "@"):
		return AttrEmail
	}
	return ""
}
