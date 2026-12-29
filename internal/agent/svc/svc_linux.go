//go:build linux

package svc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"

	"github.com/actions-fyi/hvmc/internal/agent"
)

// The systemd integration (DESIGN §4.5): the Debian package installs the
// binary in /usr/bin and the unit hvmc-agent.service
// (packaging/deb/hvmc-agent.service); the agent controls the unit through
// systemd's D-Bus API (go-systemd/dbus) and writes ufw rules while ufw is
// active.
const (
	// LinuxBinaryPath is where the package installs the binary.
	LinuxBinaryPath = "/usr/bin/hvmc"
	// UnitName is the systemd unit of the agent.
	UnitName = ServiceName + ".service"
	// UnitPath is where the package installs the unit.
	UnitPath = "/usr/lib/systemd/system/" + UnitName
	// RestartDelay is the unit's RestartSec.
	RestartDelay = 5 * time.Second
	// StopTimeout is the unit's TimeoutStopSec: the drain plus a margin,
	// like the Windows preshutdown timeout.
	StopTimeout = agent.DrainTimeout + 10*time.Second
)

// systemd is the part of go-systemd's *dbus.Conn the platform uses.
type systemd interface {
	GetUnitPropertiesContext(ctx context.Context, unit string) (map[string]any, error)
	GetUnitTypePropertiesContext(ctx context.Context, unit, unitType string) (map[string]any, error)
	StartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	StopUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	ReloadContext(ctx context.Context) error
	ResetFailedUnitContext(ctx context.Context, name string) error
	Close()
}

// linuxPlatform implements Platform with systemd and ufw.
type linuxPlatform struct {
	clk agent.Clock
	// dial connects to systemd's system bus.
	dial func(ctx context.Context) (systemd, error)
	ufw  ufw
	euid func() int
	// units is systemUnits.
	units string
}

// caseInsensitivePaths is false: Linux paths are case-sensitive.
const caseInsensitivePaths = false

// NewPlatform returns the systemd integration.
func NewPlatform(clk agent.Clock) (Platform, error) {
	return &linuxPlatform{
		clk: clk,
		dial: func(ctx context.Context) (systemd, error) {
			return dbus.NewSystemConnectionContext(ctx)
		},
		ufw:  ufw{path: ufwPath, run: runUFW},
		euid: os.Geteuid, units: systemUnits,
	}, nil
}

// ConfigurePackagedService returns ErrUnsupported: the Debian package's
// unit file holds the whole configuration; only the MSI runs it.
func ConfigurePackagedService(agent.Clock) error { return ErrUnsupported }

// Describe names the systemd integration's steps; Linux has no Hyper-V
// Administrators.
func (p *linuxPlatform) Describe() Labels {
	return Labels{
		Firewall:            "in ufw (only while ufw is active)",
		RemoveFirewallRules: "Removed the ufw rules (comment " + ufwComment + ")",
		ReleaseKubelet:      "Removed the drop-in of --kubelet-unit",
		Logs:                "journalctl -u " + ServiceName,
	}
}

func (p *linuxPlatform) CheckPrivileges() error {
	if p.euid() != 0 {
		return errors.New("enrolling the agent's systemd service needs root; run it with sudo")
	}
	return nil
}

// FindPwsh fails: the host agent manages Hyper-V and runs on Windows only.
func (p *linuxPlatform) FindPwsh() (string, error) {
	return "", errors.New("the host agent runs on the Windows Hyper-V host only; enroll the guest role on Linux")
}

// The host role is refused on Linux (FindPwsh), so there is no group.
func (p *linuxPlatform) AddHyperVAdmin() error    { return nil }
func (p *linuxPlatform) RemoveHyperVAdmin() error { return nil }

// withSystemd runs f with a connection to systemd.
func (p *linuxPlatform) withSystemd(ctx context.Context, f func(systemd) error) error {
	conn, err := p.dial(ctx)
	if err != nil {
		return fmt.Errorf("connect to systemd: %w", err)
	}
	defer conn.Close()
	return f(conn)
}

func (p *linuxPlatform) ServiceState() (State, uint32, error) {
	var (
		state State
		pid   uint32
	)
	err := p.withSystemd(context.Background(), func(c systemd) error {
		var err error
		state, pid, err = unitState(context.Background(), c)
		return err
	})
	return state, pid, err
}

// unitState maps the unit's LoadState and ActiveState to a State.
func unitState(ctx context.Context, c systemd) (State, uint32, error) {
	props, err := c.GetUnitPropertiesContext(ctx, UnitName)
	if err != nil {
		return "", 0, err
	}
	load, _ := props["LoadState"].(string)
	active, _ := props["ActiveState"].(string)
	if load == "not-found" && (active == "inactive" || active == "") {
		return NotInstalled, 0, nil
	}
	// MainPID is a property of the Service interface, not of Unit.
	svcProps, err := c.GetUnitTypePropertiesContext(ctx, UnitName, "Service")
	if err != nil {
		return "", 0, err
	}
	pid, _ := svcProps["MainPID"].(uint32)
	switch active {
	case "active", "reloading":
		return Running, pid, nil
	case "activating":
		return StartPending, pid, nil
	case "deactivating":
		return StopPending, pid, nil
	case "inactive", "failed":
		return Stopped, 0, nil
	default:
		return Other, pid, nil
	}
}

// StartService starts the unit and waits for the start job. With
// Type=notify the job is done only once the agent sent READY=1.
func (p *linuxPlatform) StartService(ctx context.Context) error {
	return p.withSystemd(ctx, func(c systemd) error {
		_ = c.ResetFailedUnitContext(ctx, UnitName) // a failed unit from an earlier attempt
		return runJob(ctx, "start", func(ch chan<- string) (int, error) { return c.StartUnitContext(ctx, UnitName, "replace", ch) })
	})
}

// StopService stops the unit and waits for the stop job.
func (p *linuxPlatform) StopService(ctx context.Context) error {
	return p.withSystemd(ctx, func(c systemd) error {
		return runJob(ctx, "stop", func(ch chan<- string) (int, error) { return c.StopUnitContext(ctx, UnitName, "replace", ch) })
	})
}

// runJob queues a systemd job and waits for its result.
func runJob(ctx context.Context, what string, queue func(chan<- string) (int, error)) error {
	ch := make(chan string, 1)
	if _, err := queue(ch); err != nil {
		return fmt.Errorf("%s %s: %w", what, UnitName, err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result := <-ch:
		if result != "done" {
			return fmt.Errorf("%s %s: job %s (see journalctl -u %s)", what, UnitName, result, ServiceName)
		}
		return nil
	}
}

// SetFirewallRules replaces the agent's ufw rules while ufw is active;
// otherwise it touches no firewall (DESIGN §4.5).
func (p *linuxPlatform) SetFirewallRules(rules []FirewallRule) error {
	return p.ufw.set(context.Background(), rules)
}

// RemoveFirewallRules removes the agent's ufw rules, active or not.
func (p *linuxPlatform) RemoveFirewallRules() error {
	return p.ufw.remove(context.Background())
}

// HandOverState gives the state directory's files to its owner. The unit
// runs as a dynamic user (DynamicUser=, StateDirectory=hvmc): at a start
// systemd hands the directory over recursively only while the directory
// itself is not the dynamic user's yet, so files root writes into an
// already handed-over directory (enrolling again) would stay unreadable for
// the agent. A directory root still owns is left to systemd.
func (p *linuxPlatform) HandOverState(paths agent.Paths) error {
	return handOver(paths.State)
}

func handOver(state string) error {
	dir, err := filepath.EvalSymlinks(state) // /var/lib/hvmc -> /var/lib/private/hvmc
	if err != nil {
		return err
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return nil
	}
	uid, gid := int(st.Uid), int(st.Gid)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return root.Lchown(path, uid, gid)
	})
}
