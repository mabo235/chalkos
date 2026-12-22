package main

import (
	"io"

	"github.com/chalkos-dev/chalkos/pkg/refusals"
)

// printRefusal prints r to w, standard output, as a report of refusals. Line breaks and the other
// runes that refusals.Unprintable reports become spaces.
//
// The message may quote any value of the documents. That is safe, because they contain no secret
// values: a renderer only sees the reference of a secretRef, and chalkd hashes everything else that
// could contain one.
//
// A template's refuse can make an invalid refusal. It is not printed here. main prints it on
// standard error like any error, and the output fails.
func printRefusal(w io.Writer, r *refusals.Error) {
	x := r.Refusal
	x.Message = refusals.Printable(x.Message)
	if x.Check() != nil {
		return
	}
	if data, err := refusals.Encode([]refusals.Refusal{x}); err == nil {
		_, _ = w.Write(data)
	}
}
