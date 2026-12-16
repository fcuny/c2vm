package main

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"fcuny.net/c2vm/internal/guest"
	"fcuny.net/c2vm/internal/vm"
)

func TestParseSave(t *testing.T) {
	opts, err := parseSave([]string{"nginx:stable", "-o", "nginx.ext4", "-cache-dir", "/tmp/c2vm"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.image != "nginx:stable" || opts.out != "nginx.ext4" || opts.cacheDir != "/tmp/c2vm" {
		t.Errorf("unexpected options: %+v", opts)
	}
	if opts.platform.OS != "linux" || opts.platform.Architecture != runtime.GOARCH {
		t.Errorf("platform = %+v, want linux/%s", opts.platform, runtime.GOARCH)
	}
}

func TestParseSaveDefaultCacheDir(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "/xdg/cache")
	t.Setenv("HOME", "/home/user")
	opts, err := parseSave([]string{"alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(opts.cacheDir, "/c2vm") {
		t.Errorf("cache dir = %q, want a c2vm directory in the user's cache", opts.cacheDir)
	}
}

func TestParseBoot(t *testing.T) {
	// Flags can come before or after the image.
	opts, err := parseBoot([]string{"-kernel", "vmlinux", "alpine:3.24", "-cpus", "2", "-memory", "1024"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.image != "alpine:3.24" || opts.kernel != "vmlinux" || opts.cpus != 2 || opts.memoryMiB != 1024 {
		t.Errorf("unexpected options: %+v", opts)
	}
}

func TestParseBootCommand(t *testing.T) {
	// Everything after -- is the command, flags included.
	opts, err := parseBoot([]string{"-cpus", "2", "alpine", "--", "ls", "-l", "--", "/"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.image != "alpine" || opts.cpus != 2 {
		t.Errorf("unexpected options: %+v", opts)
	}
	if got, want := strings.Join(opts.command, " "), "ls -l -- /"; got != want {
		t.Errorf("command = %q, want %q", got, want)
	}

	opts, err = parseBoot([]string{"alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.command != nil {
		t.Errorf("command = %q, want none", opts.command)
	}
}

func TestParseBootEnv(t *testing.T) {
	t.Setenv("C2VM_TEST_SET", "from host")
	opts, err := parseBoot([]string{"-e", "A=1", "alpine", "-e", "B=x=y", "-e", "C2VM_TEST_SET", "-e", "C2VM_TEST_UNSET", "-e", "EMPTY="})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"A=1", "B=x=y", "C2VM_TEST_SET=from host", "EMPTY="}
	if strings.Join(opts.env, "\n") != strings.Join(want, "\n") {
		t.Errorf("env = %q, want %q", opts.env, want)
	}
}

func TestParseBootTTY(t *testing.T) {
	for _, flag := range []string{"-t", "-it"} {
		opts, err := parseBoot([]string{flag, "alpine", "--", "sh"})
		if err != nil {
			t.Fatal(err)
		}
		if !opts.tty {
			t.Errorf("%s: tty isn't set", flag)
		}
	}
}

func TestParseBootStdin(t *testing.T) {
	opts, err := parseBoot([]string{"-i", "fedora", "--", "bash"})
	if err != nil {
		t.Fatal(err)
	}
	if !opts.stdin {
		t.Error("-i: stdin isn't set")
	}
	if opts.tty {
		t.Error("-i: tty is set")
	}

	opts, err = parseBoot([]string{"fedora", "--", "bash"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.stdin {
		t.Error("stdin is set without -i")
	}
}

func TestParseBootVolumes(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Mkdir("src", 0755); err != nil {
		t.Fatal(err)
	}

	opts, err := parseBoot([]string{"-v", "./src:/src", "-v", dir + ":/data/:ro", "-v", ".:/work:rw", "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	// t.TempDir may be behind a symlink, e.g. /var on macOS: compare
	// with the path the current directory resolves to.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	want := []volume{
		{source: filepath.Join(cwd, "src"), target: "/src"},
		{source: dir, target: "/data", readOnly: true},
		{source: cwd, target: "/work"},
	}
	if !slices.Equal(opts.volumes, want) {
		t.Errorf("volumes = %+v, want %+v", opts.volumes, want)
	}
}

func TestParseBootVolumeErrors(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("file", nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("src", 0755); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"-v", "./src"},                       // no target
		{"-v", "./src:/src:rx"},               // unknown option
		{"-v", "./src:/src:ro:z"},             // too many fields
		{"-v", "src:/src"},                    // a named volume
		{"-v", "./missing:/src"},              // doesn't exist
		{"-v", "./file:/file"},                // not a directory
		{"-v", "./src:src"},                   // relative target
		{"-v", "./src:/"},                     // over the root
		{"-v", "./src:/a", "-v", "./src:/a/"}, // the same target twice
	} {
		if _, err := parseBoot(append(args, "alpine")); err == nil {
			t.Errorf("parseBoot(%q) succeeded, want an error", args)
		}
	}
}

func TestParseBootSystem(t *testing.T) {
	dir := t.TempDir()
	// -t, -v and -scratch apply to system mode.
	opts, err := parseBoot([]string{"-system", "-t", "-v", dir + ":/data", "-scratch", "20G", "fedora-bootc"})
	if err != nil {
		t.Fatal(err)
	}
	if !opts.system || !opts.tty {
		t.Errorf("system = %v, tty = %v, want both set", opts.system, opts.tty)
	}

	opts, err = parseBoot([]string{"fedora-bootc"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.system {
		t.Error("system is set without -system")
	}

	// What's for a command doesn't apply yet.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-system", "fedora-bootc", "--", "true"}, "doesn't run a command"},
		{[]string{"-system", "-i", "fedora-bootc"}, "-i"},
		{[]string{"-system", "-e", "A=1", "fedora-bootc"}, "-e"},
	} {
		err := bootErr(tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("parsing %q = %v, want an error containing %q", tc.args, err, tc.want)
		}
	}
}

func TestGuestConfig(t *testing.T) {
	image := ocispec.ImageConfig{
		Entrypoint: []string{"/entrypoint"},
		Cmd:        []string{"serve"},
		Env:        []string{"A=1"},
		User:       "app",
		WorkingDir: "/srv",
	}

	config, err := guestConfig(bootOptions{command: []string{"sh"}, env: envFlag{"B=2"}, tty: true}, image)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/entrypoint", "sh"}; !slices.Equal(config.Args, want) {
		t.Errorf("args = %q, want %q", config.Args, want)
	}
	if want := []string{"A=1", "B=2", "TERM=" + defaultTerm}; !slices.Equal(config.Env, want) {
		t.Errorf("env = %q, want %q", config.Env, want)
	}
	if config.System {
		t.Error("system is set without -system")
	}

	// The image's own init runs: nothing of its command applies.
	config, err = guestConfig(bootOptions{system: true, tty: true}, image)
	if err != nil {
		t.Fatal(err)
	}
	want := guest.Config{Protocol: guest.Protocol, System: true}
	if !reflect.DeepEqual(config, want) {
		t.Errorf("config = %+v, want %+v", config, want)
	}

	// Nor does the image need a command.
	if _, err := guestConfig(bootOptions{system: true}, ocispec.ImageConfig{}); err != nil {
		t.Errorf("an image without a command: %v", err)
	}
}

func TestConfigure(t *testing.T) {
	opts := bootOptions{
		stdin: true,
		volumes: volumeFlag{
			{source: "/host/src", target: "/src"},
			{source: "/host/data", target: "/data", readOnly: true},
		},
	}
	var config guest.Config
	shares := configure(opts, &config)

	if config.TTY || !config.Stdin {
		t.Errorf("TTY = %v, Stdin = %v, want false, true", config.TTY, config.Stdin)
	}
	wantShares := []vm.Share{
		{Path: "/host/src", Tag: "c2vm0"},
		{Path: "/host/data", Tag: "c2vm1", ReadOnly: true},
	}
	if !slices.Equal(shares, wantShares) {
		t.Errorf("shares = %+v, want %+v", shares, wantShares)
	}
	// init finds each directory by the tag the VM shares it with.
	wantMounts := []guest.Mount{
		{Tag: "c2vm0", Target: "/src"},
		{Tag: "c2vm1", Target: "/data", ReadOnly: true},
	}
	if !slices.Equal(config.Mounts, wantMounts) {
		t.Errorf("mounts = %+v, want %+v", config.Mounts, wantMounts)
	}
}

func TestConfigureTTY(t *testing.T) {
	// With -t, the command reads the console: -i changes nothing.
	var config guest.Config
	if shares := configure(bootOptions{tty: true, stdin: true}, &config); shares != nil {
		t.Errorf("shares = %+v, want none", shares)
	}
	if !config.TTY || config.Stdin {
		t.Errorf("TTY = %v, Stdin = %v, want true, false", config.TTY, config.Stdin)
	}
}

func TestTerminalEnv(t *testing.T) {
	if got := terminalEnv([]string{"A=1"}); strings.Join(got, " ") != "A=1 TERM="+defaultTerm {
		t.Errorf("TERM isn't set to the default: %q", got)
	}
	// The image's TERM, or -e's, wins.
	if got := terminalEnv([]string{"TERM=linux"}); strings.Join(got, " ") != "TERM=linux" {
		t.Errorf("TERM was overridden: %q", got)
	}
}

func TestParseBootDefaultKernel(t *testing.T) {
	opts, err := parseBoot([]string{"alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.kernel != defaultKernel {
		t.Errorf("kernel = %q, want %q", opts.kernel, defaultKernel)
	}
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct {
		parse func([]string) error
		args  []string
		want  string
	}{
		{saveErr, nil, "an image is required"},
		{saveErr, []string{"alpine", "nginx"}, "expected one image"},
		{saveErr, []string{"-platform", "windows/amd64", "alpine"}, "only linux"},
		{saveErr, []string{"-platform", "linux/not-an-arch/x/y", "alpine"}, "invalid -platform"},
		{bootErr, []string{"-kernel", "k", "-cpus", "0", "alpine"}, "-cpus"},
		{bootErr, []string{"-kernel", "k", "-memory", "0", "alpine"}, "-memory"},
		{bootErr, []string{"alpine", "--"}, "expected a command"},
		{bootErr, []string{"-e", "=1", "alpine"}, "the name is empty"},
		{bootErr, []string{"--", "echo", "hi"}, "an image is required"},
		{bootErr, []string{"alpine", "nginx", "--", "echo"}, "expected one image"},
	} {
		err := tc.parse(tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("parsing %q = %v, want an error containing %q", tc.args, err, tc.want)
		}
	}
}

func TestParseBootScratch(t *testing.T) {
	opts, err := parseBoot([]string{"-scratch", "20G", "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.scratch != 20<<30 {
		t.Errorf("scratch = %d, want 20 GiB", opts.scratch)
	}

	opts, err = parseBoot([]string{"alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.scratch != 0 {
		t.Errorf("scratch = %d without -scratch, want 0", opts.scratch)
	}

	for _, value := range []string{"63M", "0G", "-1G", "20", "20GB", "1.5G", "", "65T"} {
		if err := bootErr([]string{"-scratch", value, "alpine"}); err == nil {
			t.Errorf("-scratch %q was accepted", value)
		}
	}
	for _, value := range []string{"64M", "64T"} {
		if err := bootErr([]string{"-scratch", value, "alpine"}); err != nil {
			t.Errorf("-scratch %s: %v", value, err)
		}
	}
}

func TestParseSize(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want int64
	}{
		{"64M", 64 << 20},
		{"512m", 512 << 20},
		{"20G", 20 << 30},
		{"1T", 1 << 40},
	} {
		got, err := parseSize(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("parseSize(%q) = %d, %v, want %d", tt.in, got, err, tt.want)
		}
	}
	for _, in := range []string{"", "G", "20", "20K", "20GiB", "1.5G", "0M", "-2G", "+2G", " 2G", "9999999999T"} {
		if got, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestFormatSize(t *testing.T) {
	for _, tt := range []struct {
		in   int64
		want string
	}{
		{64 << 20, "64M"},
		{1 << 30, "1G"},
		{1536 << 20, "1536M"},
		{2 << 40, "2T"},
		{(1 << 30) + 1, "1024M"},
	} {
		if got := formatSize(tt.in); got != tt.want {
			t.Errorf("formatSize(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCreateScratch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scratch.img")
	if err := createScratch(path, 1<<30); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 1<<30 {
		t.Errorf("size = %d, want 1 GiB", fi.Size())
	}
	// Only c2vm's user can read what the command wrote.
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 600", fi.Mode().Perm())
	}
	// Sparse: it takes no space until the VM writes to it.
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Blocks*512 >= 1<<20 {
		t.Errorf("%d bytes allocated, want a sparse file", st.Blocks*512)
	}

	// It never reuses a file that's already there.
	if err := createScratch(path, 1<<30); err == nil {
		t.Error("createScratch replaced an existing file")
	}
}

func saveErr(args []string) error { _, err := parseSave(args); return err }
func bootErr(args []string) error { _, err := parseBoot(args); return err }
