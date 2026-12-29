package cli

import (
	"errors"
	"io"
	"testing"

	"github.com/peakacom/peaka-cli/internal/api"
)

// An unknown word below any command group is a usage error, exit 2, as the README's exit code contract says
// (DEV-4437): cobra checks this only at the root, so `peaka projects frobnicate` used to print help and exit 0.
func TestUnknownSubcommandIsAUsageError(t *testing.T) {
	t.Setenv("PEAKA_CONFIG_DIR", t.TempDir())
	previous := rt
	defer func() { rt, gf.format = previous, "" }()

	for _, args := range [][]string{
		{"frobnicate"},
		{"projects", "frobnicate"},
		{"connections", "types", "frobnicate"},
		{"governance", "masks", "frobnicate"},
		{"metadata", "descriptions", "set", "frobnicate"},
		{"projects", "frobnicate", "--format", "json"},
		{"help", "projects", "frobnicate"},
	} {
		root := newRoot()
		root.SetArgs(args)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		_, err := root.ExecuteC()
		if err == nil {
			t.Errorf("%q succeeded", args)
			continue
		}
		var xe *api.ExitError
		if errors.As(err, &xe) && xe.Code != api.ExitUsage {
			t.Errorf("%q exits %d, want %d: %v", args, xe.Code, api.ExitUsage, err)
		}
		// errors that are not ExitError (cobra's own, at the root) are reported as usage errors by reportError
	}
}

// A group given no subcommand still prints its help and succeeds, and known subcommands still resolve.
func TestCommandGroupWithoutArgsPrintsHelp(t *testing.T) {
	t.Setenv("PEAKA_CONFIG_DIR", t.TempDir())
	previous := rt
	defer func() { rt, gf.format = previous, "" }()

	for _, args := range [][]string{
		{"projects"},
		{"connections", "types"},
		{"projects", "--help"},
		{"projects", "list", "--help"},
	} {
		root := newRoot()
		root.SetArgs(args)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		if _, err := root.ExecuteC(); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
}
