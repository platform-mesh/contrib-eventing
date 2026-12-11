/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

// Package transform holds what a Subscription's transform means, whichever
// engine runs it: the expression sees the whole event and returns only what
// changes.
package transform

import (
	"fmt"

	"github.com/recolabs/gnata"
)

// Check parses a JSONata expression. Only the parser runs, so an expression
// that passes can still fail on an event.
func Check(expr string) error {
	_, err := gnata.Compile(expr)
	return err
}

// Wrap makes a Subscription's expression return the whole event: its result
// merged over the event, with the event's id and specversion. A result that
// isn't an object fails the event, so nothing is dropped quietly. expr must
// pass Check, or it could reach out of the wrapper.
func Wrap(expr string) string {
	return fmt.Sprintf(`(
  $in := $;
  $out := (
%s
  );
  $type($out) = "object"
    ? $merge([$in, $out, {"specversion": "1.0", "id": $in.id}])
    : $error("the transform must return an object, not " & ($exists($out) ? $type($out) : "nothing"))
)`, expr)
}
