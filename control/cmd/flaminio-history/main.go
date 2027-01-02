// Command flaminio-history records what a client of a block device did, for the check of its
// history (docs/issues/49; pkg/blockhistory). Its commands, all but seal on Linux only:
//
//	flaminio-history run --device DEV --segment N --history PATH --run-nonce HEX64 --node NAME \
//	    --blocks B,B,... --max-bytes N        run a segment's client until SIGTERM; SIGUSR1 comes before a kill
//	flaminio-history end --history PATH       end the segment, once its client is gone
//	flaminio-history status --history PATH    print the number of successful answers
//	flaminio-history clock                    print the boot id and CLOCK_BOOTTIME in ns
//	flaminio-history kill-at --pid PID --exe PATH --unit UNIT --history PATH
//	                                          SIGKILL the unit's process while a write is in flight; print
//	                                          the boot id and the clock just before and just after
//	flaminio-history seal --run-dir DIR       write the manifest of a run's segments
//
// It exits 0, 1 for a failure and 2 for bad usage, and says why in one line on stderr.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/flaminio/flaminio/pkg/blockhistory"
)

// usageError is a refused command line.
type usageError struct{ error }

func usagef(format string, args ...any) error { return usageError{fmt.Errorf(format, args...)} }

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// run runs one command and returns its exit code.
func run(args []string, stdout, stderr io.Writer) int {
	err := dispatch(args, stdout)
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, "flaminio-history:", oneLine(err.Error()))
	if errors.As(err, new(usageError)) {
		return 2
	}
	return 1
}

func dispatch(args []string, stdout io.Writer) error {
	names := strings.Join(slices.Sorted(maps.Keys(commands)), "|")
	if len(args) == 0 {
		return usagef("usage: flaminio-history %s [flags]", names)
	}
	command, ok := commands[args[0]]
	if !ok {
		return usagef("unknown command %q, not %s", args[0], names)
	}
	return command(args[1:], stdout)
}

// oneLine keeps a message on one line of printable text, whatever an argument or a path holds.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if strconv.IsPrint(r) {
			return r
		}
		return '?'
	}, strings.ReplaceAll(s, "\n", "; "))
}

// parseFlags returns the values of the named flags. Each must be given, once, and nothing else.
func parseFlags(args []string, names ...string) (map[string]string, error) {
	values := map[string]string{}
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	for _, name := range names {
		fs.Func(name, "", func(s string) error {
			if _, twice := values[name]; twice {
				return errors.New("given twice")
			}
			values[name] = s
			return nil
		})
	}
	if err := fs.Parse(args); err != nil {
		return nil, usageError{err}
	}
	if fs.NArg() > 0 {
		return nil, usagef("unexpected argument %q", fs.Arg(0))
	}
	for _, name := range names {
		if values[name] == "" {
			return nil, usagef("--%s is required", name)
		}
	}
	return values, nil
}

func seal(args []string, _ io.Writer) error {
	v, err := parseFlags(args, "run-dir")
	if err != nil {
		return err
	}
	return blockhistory.Seal(v["run-dir"])
}
