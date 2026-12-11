package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

const startupDiagnosticFlag = "startup-diagnostic"

// These fields deliberately cannot contain a path, extra argument, error
// message, config value, URL or operating-system account name.
type startupDiagnosticEntry struct {
	Kind  string `json:"kind"`
	Stage string `json:"stage"`
	State string `json:"state"`
	Class string `json:"class,omitempty"`
	Errno uint64 `json:"errno,omitempty"`
}

type startupDiagnostic struct{ output io.Writer }

func startupDiagnosticFor(cmd *cobra.Command) *startupDiagnostic {
	enabled, _ := cmd.Flags().GetBool(startupDiagnosticFlag)
	if !enabled {
		return nil
	}
	return &startupDiagnostic{cmd.ErrOrStderr()}
}

// Cobra cannot always read a local flag when parsing has already failed.
// Check the explicit opt-in token without ever serializing argv into the trace.
func startupDiagnosticRequested(args []string) bool {
	wanted := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--"+startupDiagnosticFlag {
			wanted = true
		} else if value, ok := strings.CutPrefix(arg, "--"+startupDiagnosticFlag+"="); ok {
			wanted, _ = strconv.ParseBool(value)
		}
	}
	return wanted
}

func (d *startupDiagnostic) stage(stage, state string) {
	if d != nil {
		_ = json.NewEncoder(d.output).Encode(startupDiagnosticEntry{Kind: "patris-startup", Stage: stage, State: state})
	}
}

// failure returns whether an operator opted into the sanitized diagnostic
// report. Report the ordinary error as before when that mode is not selected.
func (d *startupDiagnostic) failure(stage string, err error) bool {
	if d == nil {
		return false
	}
	entry := startupDiagnosticEntry{Kind: "patris-startup", Stage: stage, State: "failed"}
	var syntax *json.SyntaxError
	var jsonType *json.UnmarshalTypeError
	var errno syscall.Errno
	switch {
	case errors.Is(err, fs.ErrInvalid):
		entry.Class = "invalid"
	case errors.Is(err, fs.ErrPermission):
		entry.Class = "permission"
	case errors.Is(err, fs.ErrNotExist):
		entry.Class = "not_found"
	case errors.As(err, &syntax):
		entry.Class = "json_syntax"
	case errors.As(err, &jsonType):
		entry.Class = "json_type"
	case errors.As(err, &errno):
		entry.Class = "os_error"
	default:
		entry.Class = "other"
	}
	if errors.As(err, &errno) {
		entry.Errno = uint64(errno)
	}
	_ = json.NewEncoder(d.output).Encode(entry)
	return true
}
