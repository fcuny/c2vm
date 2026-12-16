//go:build darwin

package vz

import (
	"bytes"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"testing"

	"fcuny.net/c2vm/internal/guest"
	"fcuny.net/c2vm/internal/vm"
)

func TestBoots(t *testing.T) {
	errOther := errors.New("other")
	for _, tt := range []struct {
		name string
		// results are what each boot returns, in order.
		results  []error
		wantErr  error // nil, errOther, or errBootStuck for giving up
		wantRuns int
	}{
		{"first boot", []error{nil}, nil, 1},
		{"restarted", []error{errBootStuck, errBootStuck, nil}, nil, 3},
		{"gives up", []error{errBootStuck, errBootStuck, errBootStuck}, errBootStuck, 3},
		// Only a stuck boot is restarted: anything else may have run
		// the command.
		{"other error", []error{errOther}, errOther, 1},
		{"other error after a restart", []error{errBootStuck, errOther}, errOther, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			runs := 0
			code, err := boots(3, func(n int) (int, error) {
				if n != runs {
					t.Errorf("boot %d called as boot %d", runs, n)
				}
				runs++
				if runs > len(tt.results) {
					t.Fatalf("boot called %d times, want %d", runs, len(tt.results))
				}
				if err := tt.results[runs-1]; err != nil {
					return 0, err
				}
				return 7, nil
			})
			if runs != tt.wantRuns {
				t.Errorf("%d boots, want %d", runs, tt.wantRuns)
			}
			switch tt.wantErr {
			case nil:
				if err != nil || code != 7 {
					t.Errorf("boots = %d, %v, want 7, nil", code, err)
				}
			case errBootStuck:
				// The last boot's error, which says it was stuck, isn't
				// the one to report: c2vm gave up on restarting.
				if err == nil || errors.Is(err, errBootStuck) || !strings.Contains(err.Error(), "3 times") {
					t.Errorf("boots = %v, want an error saying the vm didn't start 3 times", err)
				}
			default:
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("boots = %v, want %v", err, tt.wantErr)
				}
			}
			// Giving up isn't a restart.
			restarts := tt.wantRuns - 1
			if got := strings.Count(logs.String(), "restarting the vm"); got != restarts {
				t.Errorf("%d restarts logged, want %d:\n%s", got, restarts, logs.String())
			}
		})
	}
}

func TestStopped(t *testing.T) {
	log.SetOutput(&bytes.Buffer{})
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	errCutShort := errors.New("cut short")
	ok := &status{code: 3}
	cutShort := &status{code: 3, err: errCutShort}
	for _, tt := range []struct {
		name     string
		reported *status
		cause    stopCause
		wantCode int
		wantErr  string // a substring, or "" for none
		wantIs   error
	}{
		{"status", ok, stopCause{}, 3, "", nil},
		{"status cut short", cutShort, stopCause{}, 3, "", errCutShort},
		{"no status", nil, stopCause{}, 0, "without reporting", nil},
		// The status was sent before c2vm stopped the VM: it stands.
		{"status, then interrupted", ok, stopCause{interrupted: 2}, 3, "", nil},
		// Output cut short because c2vm stopped the VM: the reason wins.
		{"cut short by an interrupt", cutShort, stopCause{interrupted: 2}, 130, "", nil},
		{"cut short by a panic", cutShort, stopCause{panicked: true}, 0, "panicked", nil},
		{"panicked", nil, stopCause{panicked: true}, 0, "panicked", nil},
		{"interrupted", nil, stopCause{interrupted: 15}, 143, "", nil},
		{"stuck", nil, stopCause{stuck: true}, 0, "", errBootStuck},
		// System mode runs no command: powering off is a clean stop.
		{"system, powered off", nil, stopCause{system: true}, 0, "", nil},
		// init failed before handing over to the image's init.
		{"system, init failed", &status{code: 1}, stopCause{system: true}, 1, "", nil},
		{"system, interrupted", nil, stopCause{system: true, interrupted: 2}, 130, "", nil},
		{"system, panicked", nil, stopCause{system: true, panicked: true}, 0, "panicked", nil},
		{"system, stuck", nil, stopCause{system: true, stuck: true}, 0, "", errBootStuck},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, err := stopped(tt.reported, tt.cause)
			if code != tt.wantCode {
				t.Errorf("code = %d, want %d", code, tt.wantCode)
			}
			switch {
			case tt.wantIs != nil:
				if !errors.Is(err, tt.wantIs) {
					t.Errorf("err = %v, want %v", err, tt.wantIs)
				}
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("err = %v, want one containing %q", err, tt.wantErr)
				}
			case err != nil:
				t.Errorf("err = %v, want none", err)
			}
		})
	}
}

func TestShutdown(t *testing.T) {
	// A guest that reboots is restarted, so the VM would never stop.
	if got := New().Shutdown(); got != guest.ShutdownPowerOff {
		t.Errorf("Shutdown() = %q, want %q", got, guest.ShutdownPowerOff)
	}
}

func TestKernelCommandLine(t *testing.T) {
	// Job mode leaves SELinux as the kernel has it: no policy loads.
	if got := kernelCommandLine(vm.Spec{}); got != commandLine {
		t.Errorf("job mode: %q, want %q", got, commandLine)
	}
	// System mode keeps everything the job mode's has, and turns SELinux
	// off, for images whose files have no labels.
	got := strings.Fields(kernelCommandLine(vm.Spec{System: true}))
	for _, want := range append(strings.Fields(commandLine), "selinux=0", "systemd.mask=serial-getty@hvc1.service") {
		if !slices.Contains(got, want) {
			t.Errorf("system mode: %q is missing %s", got, want)
		}
	}
}

func TestKernelCommandLineConsole(t *testing.T) {
	tty := vm.Spec{System: true, TTY: true, Rows: 40, Columns: 120, Term: "xterm-256color"}
	size := []string{"systemd.tty.rows.hvc0=40", "systemd.tty.columns.hvc0=120"}
	term := "systemd.tty.term.hvc0=xterm-256color"
	for _, tc := range []struct {
		name    string
		spec    func(s *vm.Spec)
		want    []string
		without []string
	}{
		{"size and term", func(*vm.Spec) {}, append(size, term), nil},
		// The options are systemd's: job mode, where c2vm-init sets the
		// size itself, gets none.
		{"job mode", func(s *vm.Spec) { s.System = false }, nil, append(size, term)},
		{"no terminal", func(s *vm.Spec) { s.TTY = false }, nil, append(size, term)},
		{"size unknown", func(s *vm.Spec) { s.Rows, s.Columns = 0, 0 }, []string{term}, size},
		{"no rows", func(s *vm.Spec) { s.Rows = 0 }, []string{term}, size},
		{"no term", func(s *vm.Spec) { s.Term = "" }, size, []string{"systemd.tty.term.hvc0"}},
		// A space would add a kernel option of its own.
		{"term with a space", func(s *vm.Spec) { s.Term = "xterm panic=1" }, size, []string{"systemd.tty.term.hvc0", "panic=1"}},
		{"term with a quote", func(s *vm.Spec) { s.Term = `xterm"` }, size, []string{"systemd.tty.term.hvc0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tty
			tc.spec(&spec)
			line := kernelCommandLine(spec)
			got := strings.Fields(line)
			for _, want := range tc.want {
				if !slices.Contains(got, want) {
					t.Errorf("%q is missing %s", line, want)
				}
			}
			for _, bad := range tc.without {
				if strings.Contains(line, bad) {
					t.Errorf("%q has %s", line, bad)
				}
			}
		})
	}
}

func TestValidTerm(t *testing.T) {
	for _, term := range []string{"xterm-256color", "vt220", "xterm-ghostty", "screen.xterm-256color", "rxvt-unicode+256color", "foot_extra"} {
		if !validTerm(term) {
			t.Errorf("validTerm(%q) = false, want true", term)
		}
	}
	for _, term := range []string{"", "xterm 256color", `"xterm"`, "xterm'", "xterm\t", "xterm\n", "xterm=1", "xterm;ls", "xtérm"} {
		if validTerm(term) {
			t.Errorf("validTerm(%q) = true, want false", term)
		}
	}
}

func TestCommandLine(t *testing.T) {
	args := strings.Fields(commandLine)
	// A panic that rebooted the guest would restart the VM and run the
	// command again: the host stops it instead.
	// The kernel's messages, panics included, go to their own console.
	for _, want := range []string{"console=hvc1", "ip=dhcp", "oops=panic", "panic=0"} {
		found := false
		for _, arg := range args {
			found = found || arg == want
		}
		if !found {
			t.Errorf("command line %q is missing %s", commandLine, want)
		}
	}
	for _, arg := range args {
		if arg == "console="+strings.TrimPrefix(guest.CommandConsole, "/dev/") {
			t.Errorf("command line %q puts kernel messages on the command's console", commandLine)
		}
		if strings.HasPrefix(arg, "init=") || strings.HasPrefix(arg, "root=") {
			t.Errorf("command line %q sets %s, but the initramfs' init mounts the image", commandLine, arg)
		}
	}
}
