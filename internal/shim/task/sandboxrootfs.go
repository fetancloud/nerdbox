/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package task

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"

	"github.com/containerd/nerdbox/internal/shim/sandbox"
	"github.com/containerd/nerdbox/internal/shim/task/bundle"
)

// rootfsAnnotation, followed by a container's ID, holds the JSON list of that
// container's rootfs mounts. Disks can't be added to a running VM, so the sandbox
// has to name them for the guest to mount them itself. The container is then
// created without mounts, so that nothing on the host mounts them either.
const rootfsAnnotation = "io.containerd.nerdbox.rootfs."

// SandboxRootfs holds the rootfs mounts whose disks the VM booted with.
type SandboxRootfs struct {
	reservedDisks int

	mu     sync.Mutex
	mounts map[string][]*types.Mount // by container ID, with the VM's devices
	dirs   []string                  // created here, for what describes the disks
}

// NewSandboxRootfs takes the number of disks the VM attaches on its own.
func NewSandboxRootfs(reservedDisks int) *SandboxRootfs {
	return &SandboxRootfs{reservedDisks: reservedDisks}
}

// reset forgets the disks of a failed start and removes what it created. What can't
// be removed is left for the next reset.
func (s *SandboxRootfs) reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mounts = nil
	for len(s.dirs) > 0 {
		if err := os.RemoveAll(s.dirs[0]); err != nil {
			return err
		}
		s.dirs = s.dirs[1:]
	}
	return nil
}

// attach returns the disks for the mounts that the sandbox bundle names. After an
// error, reset has to be called.
func (s *SandboxRootfs) attach(ctx context.Context, b *bundle.Bundle) ([]sandbox.Opt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var opts []sandbox.Opt
	mounts := map[string][]*types.Mount{}
	da := newDiskAllocator(s.reservedDisks)
	for _, key := range slices.Sorted(maps.Keys(b.Spec.Annotations)) {
		id, ok := strings.CutPrefix(key, rootfsAnnotation)
		if !ok {
			continue
		}
		var host []*types.Mount
		if err := json.Unmarshal([]byte(b.Spec.Annotations[key]), &host); err != nil {
			return nil, fmt.Errorf("parse %s: %w", key, err)
		}
		for _, m := range host {
			switch m.GetType() {
			case "erofs", "ext4", "format/overlay", "format/mkdir/overlay":
			default:
				return nil, fmt.Errorf("%s: a %q mount can't be a disk: %w", key, m.GetType(), errdefs.ErrInvalidArgument)
			}
		}
		// The files that describe disks have the same names for every container.
		dir, err := os.MkdirTemp(b.Path, "disks-")
		if err != nil {
			return nil, err
		}
		s.dirs = append(s.dirs, dir)
		guest, diskOpts, err := transformMounts(ctx, id, host, &da, dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if len(diskOpts) == 0 {
			return nil, fmt.Errorf("%s: no disks: %w", key, errdefs.ErrInvalidArgument)
		}
		opts = append(opts, diskOpts...)
		mounts[id] = guest
	}
	if total := s.reservedDisks + da.count(); total > 26 {
		return nil, fmt.Errorf("exceeded maximum virtio disk count: %d > 26: %w", total, errdefs.ErrInvalidArgument)
	}
	s.mounts = mounts
	return opts, nil
}

// refuseBlockVolumes fails for volumes that need a disk of their own, as the
// running VM can't get one.
func refuseBlockVolumes(_ context.Context, b *bundle.Bundle) error {
	for _, m := range b.Spec.Mounts {
		if m.Type == "ext4" && !isBindMount(m) {
			return fmt.Errorf("ext4 volume %s in a sandbox: %w", m.Destination, errdefs.ErrNotImplemented)
		}
	}
	return nil
}

// guestMounts returns what the guest has to mount for a container, or false if the
// sandbox didn't name its disks. rootfs is what the container is created with.
func (s *SandboxRootfs) guestMounts(id string, rootfs []*types.Mount) ([]*types.Mount, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	guest, ok := s.mounts[id]
	if ok && len(rootfs) > 0 {
		return nil, false, fmt.Errorf("the sandbox has the rootfs of %s, create it without mounts: %w", id, errdefs.ErrInvalidArgument)
	}
	return guest, ok, nil
}
