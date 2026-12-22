package runner

import (
	"log"
	"maps"
	"sync"

	"github.com/coreos/go-systemd/v22/journal"
)

// Journal writes a call's log lines to the journal through its native protocol. Each entry has the
// call's fields and SYSLOG_IDENTIFIER, so journalctl CHALKOS_CALL_ID=<id> shows a call's log.
type Journal struct {
	// Identifier is SYSLOG_IDENTIFIER: chalkos-hook, or chalkos-fact for command facts.
	Identifier string
	// Fields are the fields of the call, such as CHALKOS_CALL_ID, CHALKOS_FLAVOR, CHALKOS_HOOK,
	// CHALKOS_METHOD and CHALKOS_ATTEMPT.
	Fields map[string]string
	// Send sends one entry. The default is journal.Send. Tests replace it.
	Send func(message string, priority journal.Priority, vars map[string]string) error

	noted sync.Once
}

// Emit sends the line with the call's fields and the line's own fields. The latter never replace a
// field of the call. If the journal cannot be reached, Emit writes the line with log and logs the
// reason once.
func (j *Journal) Emit(l Line) {
	vars := make(map[string]string, len(l.Fields)+len(j.Fields)+1)
	maps.Copy(vars, l.Fields)
	maps.Copy(vars, j.Fields)
	vars["SYSLOG_IDENTIFIER"] = j.Identifier
	send := j.Send
	if send == nil {
		send = journal.Send
	}
	if err := send(l.Message, journal.Priority(l.Priority), vars); err != nil {
		j.noted.Do(func() { log.Printf("%s: the journal refused a line, logging here instead: %v", j.Identifier, err) })
		log.Printf("%s: %s", j.Identifier, l.Message)
	}
}
