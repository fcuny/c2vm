// Command c2vm boots container images as microVMs.
//
//	c2vm save [flags] <image>
//	c2vm boot [flags] <image> [-- command [args...]]
//	c2vm version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/renameio/v2"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"fcuny.net/c2vm/internal/cache"
	"fcuny.net/c2vm/internal/guest"
	"fcuny.net/c2vm/internal/image"
	"fcuny.net/c2vm/internal/initramfs"
	"fcuny.net/c2vm/internal/macslot"
	"fcuny.net/c2vm/internal/vm"
)

const usage = `usage: c2vm <command> [flags] <image>

Commands:
  save     pull an image and convert it for booting
  boot     boot an image as a VM
  version  print the versions of c2vm and of the c2vm-init built into it

Run c2vm <command> -h for the command's flags.
`

func main() {
	log.SetFlags(0)
	log.SetPrefix("c2vm: ")

	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "save":
		err = runSave(args)
	case "boot":
		err = runBoot(args)
	case "version", "-version", "--version":
		fmt.Println("c2vm", version())
		fmt.Println(initVersion(embeddedInit))
		return
	case "-h", "-help", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "c2vm: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}

	if errors.Is(err, flag.ErrHelp) {
		return
	}
	var exit exitError
	if errors.As(err, &exit) {
		os.Exit(int(exit))
	}
	if err != nil {
		log.Fatal(err)
	}
}

// exitError is the non-zero exit status of the command run in a VM,
// which c2vm exits with.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// commonOptions are the options of every command that pulls an image.
type commonOptions struct {
	image    string
	platform v1.Platform
	cacheDir string
}

func (c *commonOptions) register(fs *flag.FlagSet) func() error {
	var platform string
	fs.StringVar(&platform, "platform", "linux/"+runtime.GOARCH, "Platform of the image to pull")
	fs.StringVar(&c.cacheDir, "cache-dir", "", "Directory to cache images in (default: the user's cache directory)")

	return func() error {
		p, err := v1.ParsePlatform(platform)
		if err != nil {
			return fmt.Errorf("invalid -platform: %w", err)
		}
		if p.OS != "linux" {
			return fmt.Errorf("invalid -platform %q: only linux images can be booted", platform)
		}
		c.platform = *p

		if c.cacheDir == "" {
			dir, err := cache.DefaultDir()
			if err != nil {
				return err
			}
			c.cacheDir = dir
		}
		return nil
	}
}

// parse parses args, which hold one image name, with flags before or
// after it.
func parse(fs *flag.FlagSet, args []string) (string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return "", err
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}

	switch len(positional) {
	case 0:
		return "", errors.New("an image is required")
	case 1:
		return positional[0], nil
	default:
		return "", fmt.Errorf("expected one image, got %s", strings.Join(positional, " "))
	}
}

// splitCommand splits args at the first --, into c2vm's flags and image,
// and the command to run in the VM.
func splitCommand(args []string) (before, command []string, found bool) {
	for i, arg := range args {
		if arg == "--" {
			return args[:i], args[i+1:], true
		}
	}
	return args, nil, false
}

type saveOptions struct {
	commonOptions
	out string
}

func parseSave(args []string) (saveOptions, error) {
	var opts saveOptions
	fs := flag.NewFlagSet("c2vm save", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: c2vm save [flags] <image>\n\nPulls an image and converts it to an ext4 image, stored in the cache. Prints its path.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	finish := opts.register(fs)
	fs.StringVar(&opts.out, "o", "", "Also copy the ext4 image to this path")

	image, err := parse(fs, args)
	if err != nil {
		return saveOptions{}, err
	}
	opts.image = image
	return opts, finish()
}

func runSave(args []string) error {
	opts, err := parseSave(args)
	if err != nil {
		return err
	}

	_, path, err := pullImage(context.Background(), opts.commonOptions)
	if err != nil {
		return err
	}

	if opts.out != "" {
		if err := copyFile(path, opts.out); err != nil {
			return err
		}
		path = opts.out
	}
	fmt.Println(path)
	return nil
}

type bootOptions struct {
	commonOptions
	kernel     string
	initBinary string
	cpus       int64
	memoryMiB  int64
	backend    func() (vm.Backend, error)
	// command replaces the image's command when set.
	command []string
	// env is added to the image's environment, as KEY=value pairs.
	env envFlag
	// tty runs the command interactively, in the terminal.
	tty bool
	// stdin passes c2vm's stdin to the command.
	stdin bool
	// volumes are the host's directories to mount in the VM.
	volumes volumeFlag
	// scratch is the size of the scratch disk that holds the overlay's
	// writable layer, in bytes. Without it, the writable layer is a
	// tmpfs.
	scratch sizeFlag
	// system boots the image as a machine, with its own init as PID 1,
	// instead of running its command.
	system bool
}

// The sizes -scratch accepts. Below the minimum, ext4's own metadata
// takes a good part of the disk. Past the maximum, the disk is likely a
// typo, and mke2fs would spend long writing metadata for it.
const (
	minScratch = 64 << 20
	maxScratch = 64 << 40
)

// sizeFlag is a size in bytes, given with a binary unit: 512M, 20G, 1T.
type sizeFlag int64

func (s *sizeFlag) String() string {
	if *s == 0 {
		return ""
	}
	return formatSize(int64(*s))
}

func (s *sizeFlag) Set(value string) error {
	size, err := parseSize(value)
	if err != nil {
		return err
	}
	*s = sizeFlag(size)
	return nil
}

// sizeUnits are the units parseSize and formatSize know, largest first.
var sizeUnits = []struct {
	suffix string
	shift  uint
}{{"T", 40}, {"G", 30}, {"M", 20}}

// parseSize parses a size with a binary unit, M, G or T, e.g. 20G.
func parseSize(value string) (int64, error) {
	invalid := fmt.Errorf("invalid size %q: expected a number followed by M, G or T, e.g. 20G", value)
	for _, unit := range sizeUnits {
		number, ok := strings.CutSuffix(strings.ToUpper(value), unit.suffix)
		if !ok {
			continue
		}
		// Unsigned, so that a sign, + included, is refused.
		n, err := strconv.ParseUint(number, 10, 64)
		if err != nil || n < 1 {
			return 0, invalid
		}
		if n > math.MaxInt64>>unit.shift {
			return 0, fmt.Errorf("invalid size %q: too large", value)
		}
		return int64(n) << unit.shift, nil
	}
	return 0, invalid
}

// formatSize formats a size in bytes with the largest unit that divides
// it, or in MiB, rounded down.
func formatSize(size int64) string {
	for _, unit := range sizeUnits {
		if size%(1<<unit.shift) == 0 {
			return strconv.FormatInt(size>>unit.shift, 10) + unit.suffix
		}
	}
	return strconv.FormatInt(size>>20, 10) + "M"
}

// volume is a directory of the host, mounted in the VM.
type volume struct {
	// source is the directory on the host, as an absolute path.
	source string
	// target is where it's mounted in the VM.
	target   string
	readOnly bool
}

// volumeFlag is a repeatable flag of directories to mount, as with
// docker run -v: source:target, with an optional :ro or :rw. The source
// is a path on the host, absolute or relative to the current directory
// with ./ or ../; names alone would be docker's named volumes, which
// c2vm doesn't have.
type volumeFlag []volume

func (v *volumeFlag) String() string {
	var s []string
	for _, vol := range *v {
		s = append(s, vol.source+":"+vol.target)
	}
	return strings.Join(s, ",")
}

func (v *volumeFlag) Set(value string) error {
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return fmt.Errorf("invalid volume %q: expected source:target[:ro]", value)
	}
	vol := volume{source: parts[0], target: parts[1]}
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			vol.readOnly = true
		case "rw":
		default:
			return fmt.Errorf("invalid volume %q: unknown option %q, expected ro or rw", value, parts[2])
		}
	}

	if !filepath.IsAbs(vol.source) && !strings.HasPrefix(vol.source, "./") && !strings.HasPrefix(vol.source, "../") && vol.source != "." && vol.source != ".." {
		return fmt.Errorf("invalid volume %q: the source must be a path, absolute or starting with ./", value)
	}
	source, err := filepath.Abs(vol.source)
	if err != nil {
		return err
	}
	fi, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("invalid volume %q: %w", value, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("invalid volume %q: %s isn't a directory, only directories can be shared", value, source)
	}
	vol.source = source

	if !strings.HasPrefix(vol.target, "/") {
		return fmt.Errorf("invalid volume %q: the target must be an absolute path", value)
	}
	vol.target = filepath.Clean(vol.target)
	if vol.target == "/" {
		return fmt.Errorf("invalid volume %q: can't mount over /", value)
	}
	for _, other := range *v {
		if other.target == vol.target {
			return fmt.Errorf("invalid volume %q: %s is already mounted", value, vol.target)
		}
	}

	*v = append(*v, vol)
	return nil
}

// envFlag is a repeatable flag of environment variables. KEY=value sets
// KEY; KEY alone copies KEY from c2vm's environment, and is ignored when
// it isn't set there, as with docker run.
type envFlag []string

func (e *envFlag) String() string { return strings.Join(*e, ",") }

func (e *envFlag) Set(value string) error {
	key, _, hasValue := strings.Cut(value, "=")
	if key == "" {
		return fmt.Errorf("invalid variable %q: the name is empty", value)
	}
	if !hasValue {
		v, ok := os.LookupEnv(key)
		if !ok {
			return nil
		}
		value = key + "=" + v
	}
	*e = append(*e, value)
	return nil
}

func parseBoot(args []string) (bootOptions, error) {
	var opts bootOptions
	fs := flag.NewFlagSet("c2vm boot", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: c2vm boot [flags] <image> [-- command [args...]]\n\nBoots an image as a VM, with its console on the terminal. A command after -- replaces the image's command, and is passed to its entrypoint, if it has one.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	finish := opts.register(fs)
	fs.StringVar(&opts.kernel, "kernel", defaultKernel, "Kernel to boot: a file, an image with the kernel in "+kernelPath+", or a directory laid out like one")
	fs.StringVar(&opts.initBinary, "init", "", "Path to a c2vm-init binary to boot (default: the one built into c2vm)")
	fs.Int64Var(&opts.cpus, "cpus", 1, "Number of vCPUs")
	fs.Int64Var(&opts.memoryMiB, "memory", 512, "Memory for the VM, in MiB")
	fs.Var(&opts.env, "e", "Set an environment variable, as KEY=value, or KEY to copy it from c2vm's environment (repeatable)")
	fs.BoolVar(&opts.tty, "t", false, "Run the command interactively, in the terminal (Ctrl-] stops the VM)")
	fs.BoolVar(&opts.tty, "it", false, "Same as -t")
	fs.BoolVar(&opts.stdin, "i", false, "Pass stdin to the command, which otherwise reads /dev/null")
	fs.Var(&opts.volumes, "v", "Mount a directory of the host, as source:target, with :ro to make it read-only (repeatable)")
	fs.Var(&opts.scratch, "scratch", "Hold what the command writes on a disk of this size, from "+formatSize(minScratch)+" to "+formatSize(maxScratch)+", e.g. 20G, thrown away with the VM, instead of in memory (needs mkfs.ext4 from the kernel image)")
	fs.BoolVar(&opts.system, "system", false, "Boot the image as a machine: its init, "+strings.Join(guest.SystemInits, " or ")+", runs as PID 1, and the VM stops when it powers off")
	opts.backend = backendFlags(fs)

	args, command, hasCommand := splitCommand(args)
	if hasCommand && len(command) == 0 {
		return bootOptions{}, errors.New("expected a command after --")
	}
	opts.command = command

	image, err := parse(fs, args)
	if err != nil {
		return bootOptions{}, err
	}
	opts.image = image

	if opts.cpus < 1 {
		return bootOptions{}, errors.New("-cpus must be at least 1")
	}
	if opts.memoryMiB < 1 {
		return bootOptions{}, errors.New("-memory must be at least 1")
	}
	if opts.scratch != 0 && (opts.scratch < minScratch || opts.scratch > maxScratch) {
		return bootOptions{}, fmt.Errorf("-scratch must be between %s and %s", formatSize(minScratch), formatSize(maxScratch))
	}
	if opts.system {
		// They're for a command, which system mode doesn't run yet.
		switch {
		case hasCommand:
			return bootOptions{}, errors.New("-system doesn't run a command yet: boot without one, and log in on the console with -t")
		case opts.stdin:
			return bootOptions{}, errors.New("-system doesn't take -i yet: it runs no command to read stdin")
		case len(opts.env) > 0:
			return bootOptions{}, errors.New("-system doesn't take -e yet: it runs no command to pass the environment to")
		}
	}
	return opts, finish()
}

func runBoot(args []string) error {
	opts, err := parseBoot(args)
	if err != nil {
		return err
	}

	backend, err := opts.backend()
	if err != nil {
		return err
	}

	init, err := loadInit(opts.initBinary)
	if err != nil {
		return err
	}

	ctx := context.Background()

	kernel, err := resolveKernel(ctx, opts.kernel, opts.cacheDir, opts.scratch != 0)
	if err != nil {
		return err
	}
	var mkfs []byte
	if kernel.mkfs != "" {
		if mkfs, err = readMkfs(kernel.mkfs); err != nil {
			return err
		}
	}

	imageConfig, imagePath, err := pullImage(ctx, opts.commonOptions)
	if err != nil {
		return err
	}
	config, err := guestConfig(opts, imageConfig)
	if err != nil {
		return err
	}
	config.Shutdown = backend.Shutdown()
	shares := configure(opts, &config)
	if opts.tty {
		stdin := int(os.Stdin.Fd())
		if !term.IsTerminal(stdin) {
			return errors.New("-t needs a terminal on stdin")
		}
		if columns, rows, err := term.GetSize(stdin); err == nil {
			config.Rows, config.Columns = uint16(rows), uint16(columns)
		}
	}

	runDir, err := os.MkdirTemp("", "c2vm")
	if err != nil {
		return err
	}
	defer os.RemoveAll(runDir)

	var scratch string
	var started func()
	if opts.scratch != 0 {
		scratch = filepath.Join(runDir, "scratch.img")
		if err := createScratch(scratch, int64(opts.scratch)); err != nil {
			return fmt.Errorf("failed to create the scratch disk: %w", err)
		}
		config.Scratch = &guest.ScratchDisk{Device: vm.ScratchDevice, FSType: guest.FSTypeExt4}
		// The hypervisor keeps the disk open while the VM runs, so it
		// can go now: what the VM writes to it is freed when the VM
		// stops, even if c2vm is killed and can't remove runDir.
		started = func() {
			if err := os.Remove(scratch); err != nil {
				log.Printf("warning: removing the scratch disk: %v\n", err)
			}
		}
	}

	initrd := filepath.Join(runDir, "initrd.cpio")
	if err := writeInitramfs(initrd, init, config, mkfs); err != nil {
		return fmt.Errorf("failed to build the initramfs: %w", err)
	}

	// The slot is held until the VM has stopped.
	var mac net.HardwareAddr
	if slot := acquireSlot(); slot != nil {
		defer slot.Release()
		mac = slot.MAC
	}

	code, err := backend.Run(ctx, vm.Spec{
		Kernel:    kernel.kernel,
		Initrd:    initrd,
		Image:     imagePath,
		Scratch:   scratch,
		Started:   started,
		CPUs:      opts.cpus,
		MemoryMiB: opts.memoryMiB,
		TTY:       config.TTY,
		Stdin:     config.Stdin,
		Shares:    shares,
		MAC:       mac,
		System:    config.System,
		Rows:      config.Rows,
		Columns:   config.Columns,
		Term:      defaultTerm,
	})
	if err != nil {
		return err
	}
	if code != 0 {
		return exitError(code)
	}
	return nil
}

// macDirEnv names a directory for the MAC slots, instead of the user's
// cache directory. It's for the e2e tests: a test that checks a VM
// reuses the MAC of the VM before it needs slots no other c2vm takes in
// between.
const macDirEnv = "C2VM_MAC_DIR"

// acquireSlot takes a MAC slot for the VM, so that it reuses the MAC,
// and the DHCP lease, of an earlier VM (see macslot). The slots are in
// the user's cache directory, whatever -cache-dir says: a new cache
// directory per boot would otherwise mean a new MAC per boot. It
// returns nil when the VM has to make do with a random MAC: every slot
// is taken, or the slots can't be used, which isn't worth failing the
// boot for.
func acquireSlot() *macslot.Slot {
	dir := os.Getenv(macDirEnv)
	if dir == "" {
		cacheDir, err := cache.DefaultDir()
		if err != nil {
			log.Printf("warning: can't reuse a MAC address, using a random one: %v\n", err)
			return nil
		}
		dir = filepath.Join(cacheDir, "mac")
	}
	slot, err := macslot.Acquire(dir, macslot.Slots)
	if err != nil {
		log.Printf("warning: can't reuse a MAC address, using a random one: %v\n", err)
		return nil
	}
	if slot == nil {
		log.Printf("all %d MAC addresses are in use, using a random one\n", macslot.Slots)
	}
	return slot
}

// guestConfig returns init's configuration for the image, as the
// options change it. In system mode, the image's own init runs instead
// of its command, so its command, environment, user and working
// directory don't apply.
func guestConfig(opts bootOptions, imageConfig ocispec.ImageConfig) (guest.Config, error) {
	if opts.system {
		return guest.Config{Protocol: guest.Protocol, System: true}, nil
	}
	// As with docker run, the command replaces the image's command, but
	// not its entrypoint.
	if opts.command != nil {
		imageConfig.Cmd = opts.command
	}
	// The last value of a variable wins, so these override the image's.
	imageConfig.Env = append(imageConfig.Env, opts.env...)
	if opts.tty {
		imageConfig.Env = terminalEnv(imageConfig.Env)
	}
	return guest.FromImage(imageConfig)
}

// configure sets how init runs the command from the options: with a
// terminal, with stdin, and with the volumes mounted. It returns the
// directories the VM has to share for init to mount them, with the same
// tags as config's mounts.
func configure(opts bootOptions, config *guest.Config) []vm.Share {
	config.TTY = opts.tty
	// With a terminal, the command reads its input from the console.
	config.Stdin = opts.stdin && !opts.tty

	var shares []vm.Share
	for i, vol := range opts.volumes {
		tag := guest.MountTag(i)
		shares = append(shares, vm.Share{Path: vol.source, Tag: tag, ReadOnly: vol.readOnly})
		config.Mounts = append(config.Mounts, guest.Mount{Tag: tag, Target: vol.target, ReadOnly: vol.readOnly})
	}
	return shares
}

// defaultTerm is the TERM of interactive commands. The host's TERM may
// well be missing from the image's terminfo database (e.g. Ghostty's
// xterm-ghostty), while this one is almost always there, and most
// terminals are compatible with it.
const defaultTerm = "xterm-256color"

// terminalEnv sets TERM in env, unless it's already set.
func terminalEnv(env []string) []string {
	if _, ok := guest.Getenv(env, "TERM"); ok {
		return env
	}
	return append(env, "TERM="+defaultTerm)
}

// pullImage resolves the image and returns its configuration, with the
// path of its ext4 image in the cache. Both are cached, so a later boot
// can do without the registry (see resolve).
func pullImage(ctx context.Context, opts commonOptions) (ocispec.ImageConfig, string, error) {
	c := cache.New(opts.cacheDir)
	res, err := resolve(ctx, c, opts.image, opts.platform, "images", "configs")
	if err != nil {
		return ocispec.ImageConfig{}, "", err
	}

	path, cached, err := c.Get("images", res.digest, fromImage(res.img, (*image.Image).WriteExt4))
	if err != nil {
		return ocispec.ImageConfig{}, "", err
	}
	if cached {
		log.Printf("using cached %s\n", path)
	} else {
		log.Printf("wrote %s\n", path)
	}

	configPath, _, err := c.Get("configs", res.digest, fromImage(res.img, func(img *image.Image, w io.ReadWriteSeeker) error {
		raw, err := img.RawConfig()
		if err != nil {
			return err
		}
		_, err = w.Write(raw)
		return err
	}))
	if err != nil {
		return ocispec.ImageConfig{}, "", err
	}
	if err := res.record(); err != nil {
		return ocispec.ImageConfig{}, "", err
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return ocispec.ImageConfig{}, "", err
	}
	config, err := image.ParseConfig(raw)
	if err != nil {
		return ocispec.ImageConfig{}, "", fmt.Errorf("%s: %w", configPath, err)
	}
	return config, path, nil
}

// copyFile copies src to dst, atomically.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	f, err := renameio.NewPendingFile(dst, renameio.WithPermissions(0o644))
	if err != nil {
		return err
	}
	defer f.Cleanup()

	if _, err := io.Copy(f, in); err != nil {
		return err
	}
	return f.CloseAtomicallyReplace()
}

func writeInitramfs(path string, init []byte, config guest.Config, mkfs []byte) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := initramfs.Write(f, init, config, mkfs); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// createScratch creates the scratch disk at path: a sparse file of the
// given size, which only takes the space the VM writes to it. It warns
// when the filesystem has less space free than that, as the VM would
// then see I/O errors once it's full.
func createScratch(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		log.Printf("warning: can't tell how much space is free for the scratch disk: %v\n", err)
		return nil
	}
	if free := int64(st.Bavail) * int64(st.Bsize); free < size {
		log.Printf("warning: the scratch disk can grow to %s, but $TMPDIR (%s) only has %s free: the command gets I/O errors past that\n",
			formatSize(size), os.TempDir(), formatSize(free))
	}
	return nil
}
