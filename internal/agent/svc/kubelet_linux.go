//go:build linux

package svc

import (
	"bytes"
	"context"
	_ "embed" // 10-hvmc.conf
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

const (
	// systemUnits is where the administrator's units and drop-ins are.
	systemUnits = "/etc/systemd/system"
	// kubeletDropIn is the file name of the drop-in that runs `hvmc agent
	// wait-ceiling` before kubelet.
	kubeletDropIn = "10-hvmc.conf"
	// packagedDropIn is where the package installs it for RKE2 workers.
	packagedDropIn = "/usr/lib/systemd/system/rke2-agent.service.d/" + kubeletDropIn
)

// kubeletDropInFile is the drop-in; packaging/nfpm.yaml ships the same file.
//
//go:embed 10-hvmc.conf
var kubeletDropInFile []byte

// HoldKubelet writes the drop-in for unit.
func (p *linuxPlatform) HoldKubelet(ctx context.Context, unit string) error {
	dir := filepath.Join(p.units, unit+".d")
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: systemd's directories are world-readable.
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, kubeletDropIn), kubeletDropInFile, 0o644); err != nil { //nolint:gosec // G306: as above.
		return err
	}
	return p.withSystemd(ctx, func(c systemd) error { return c.ReloadContext(ctx) })
}

// ReleaseKubelet removes every drop-in HoldKubelet wrote; one that was changed
// by hand beyond recognition stays.
func (p *linuxPlatform) ReleaseKubelet(ctx context.Context) error {
	files, err := filepath.Glob(filepath.Join(p.units, "*.d", kubeletDropIn))
	if err != nil {
		return err
	}
	head, _, _ := bytes.Cut(kubeletDropInFile, []byte("\n"))
	var errs []error
	removed := false
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // G304: a drop-in in systemd's directory.
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !bytes.HasPrefix(data, head) {
			errs = append(errs, fmt.Errorf("kept %s: hvmc did not write it", f))
			continue
		}
		if err := os.Remove(f); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = true
		// Other drop-ins of the unit keep the directory.
		if err := os.Remove(filepath.Dir(f)); err != nil && !errors.Is(err, fs.ErrExist) && !errors.Is(err, syscall.ENOTEMPTY) {
			errs = append(errs, err)
		}
	}
	if removed {
		errs = append(errs, p.withSystemd(ctx, func(c systemd) error { return c.ReloadContext(ctx) }))
	}
	return errors.Join(errs...)
}
