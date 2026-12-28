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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/api/types"
	"github.com/containerd/errdefs"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/containerd/nerdbox/internal/shim/sandbox"
	"github.com/containerd/nerdbox/internal/shim/task/bundle"
)

func TestSandboxStartOptions(t *testing.T) {
	t.Run("missing config.json falls back to resource defaults, not an error", func(t *testing.T) {
		opts, err := SandboxStartOptions(false, NewSandboxRootfs(1))(context.Background(), t.TempDir())
		require.NoError(t, err)
		assert.NotEmpty(t, opts)
	})

	t.Run("config.json without Root (the real sandbox-bundle shape) is not an error", func(t *testing.T) {
		// A sandbox bundle's config.json legitimately has no Root at all —
		// a sandbox has no rootfs of its own — unlike a container bundle,
		// where a missing Root is a real error. This is the actual shape
		// containerd's sandbox controller and shimtest's sandbox suite
		// both produce, so this case must go through LoadSandboxConfig
		// successfully rather than being treated the same as a container
		// bundle missing Root.
		spec := specs.Spec{
			Annotations: map[string]string{
				"io.containerd.nerdbox.resources.cpu":    "4",
				"io.containerd.nerdbox.resources.memory": "4096",
			},
		}
		dir := t.TempDir()
		data, err := json.Marshal(spec)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o644))

		opts, err := SandboxStartOptions(false, NewSandboxRootfs(1))(context.Background(), dir)
		require.NoError(t, err)
		assert.NotEmpty(t, opts)
	})

	t.Run("malformed config.json is an error, not a silent fallback", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte("not json"), 0o644))

		_, err := SandboxStartOptions(false, NewSandboxRootfs(1))(context.Background(), dir)
		assert.Error(t, err)
	})

	t.Run("a transformer error (bad network annotation) is an error, not a silent fallback", func(t *testing.T) {
		spec := specs.Spec{
			Root: &specs.Root{Path: "rootfs"},
			Annotations: map[string]string{
				"io.containerd.nerdbox.network.0": "not-a-valid-field",
			},
		}
		dir := t.TempDir()
		data, err := json.Marshal(spec)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o644))

		_, err = SandboxStartOptions(false, NewSandboxRootfs(1))(context.Background(), dir)
		assert.Error(t, err)
	})
}

func TestSandboxRootfs(t *testing.T) {
	disks := []*types.Mount{
		{Type: "erofs", Source: "/snapshots/1/layer.erofs", Options: []string{"ro", "loop"}},
		{Type: "ext4", Source: "/snapshots/2/rwlayer.img", Options: []string{"rw", "loop"}},
		{Type: "format/mkdir/overlay", Source: "overlay", Options: []string{
			"X-containerd.mkdir.path={{ mount 1 }}/upper:0755",
			"X-containerd.mkdir.path={{ mount 1 }}/work:0755",
			"workdir={{ mount 1 }}/work", "upperdir={{ mount 1 }}/upper", "lowerdir={{ mount 0 }}",
		}},
	}
	start := func(t *testing.T, containers map[string][]*types.Mount) (*SandboxRootfs, sandbox.Options, error) {
		spec := specs.Spec{Annotations: map[string]string{}}
		for id, mounts := range containers {
			value, err := json.Marshal(mounts)
			require.NoError(t, err)
			spec.Annotations[rootfsAnnotation+id] = string(value)
		}
		data, err := json.Marshal(spec)
		require.NoError(t, err)
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o644))
		rootfs := NewSandboxRootfs(1)
		opts, err := SandboxStartOptions(false, rootfs)(context.Background(), dir)
		var out sandbox.Options
		for _, o := range opts {
			o(&out)
		}
		return rootfs, out, err
	}

	rootfs, opts, err := start(t, map[string][]*types.Mount{"web": disks})
	require.NoError(t, err)
	require.Len(t, opts.Disks, 2)
	// The VM's own disk is vda. The writable disk is allocated first.
	assert.Equal(t, disks[1].Source, opts.Disks[0].MountPath)
	assert.Zero(t, opts.Disks[0].Flags)
	assert.Equal(t, disks[0].Source, opts.Disks[1].MountPath)
	assert.Equal(t, sandbox.DiskFlagReadonly, opts.Disks[1].Flags)

	guest, attached, err := rootfs.guestMounts("web", nil)
	require.NoError(t, err)
	assert.True(t, attached)
	assert.Equal(t, []string{"/dev/vdc", "/dev/vdb", "overlay"}, []string{guest[0].Source, guest[1].Source, guest[2].Source})

	_, attached, err = rootfs.guestMounts("other", disks)
	require.NoError(t, err)
	assert.False(t, attached)

	// Whoever created it with mounts may have mounted some on the host.
	_, _, err = rootfs.guestMounts("web", disks)
	assert.Error(t, err)

	_, _, err = start(t, map[string][]*types.Mount{"web": {{Type: "bind", Source: "/etc"}}})
	assert.Error(t, err)
	for _, none := range [][]*types.Mount{nil, {}, {nil}} {
		_, _, err = start(t, map[string][]*types.Mount{"web": none})
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument)
	}

	// The VM's own disk counts too, and 26 have a letter.
	most := map[string][]*types.Mount{}
	for i := range 25 {
		most[fmt.Sprint(i)] = disks[1:2]
	}
	_, opts, err = start(t, most)
	require.NoError(t, err)
	assert.Len(t, opts.Disks, 25)
	for _, total := range []int{26, 256} {
		for i := len(most); i < total; i++ {
			most[fmt.Sprint(i)] = disks[1:2]
		}
		_, _, err = start(t, most)
		assert.ErrorIs(t, err, errdefs.ErrInvalidArgument, "%d disks", total)
	}

	// Many layers share a disk, which must not be another container's.
	layers := func(name string) (out []*types.Mount) {
		file := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(file, make([]byte, 4096), 0o644))
		for range gptLayerThreshold + 1 {
			out = append(out, &types.Mount{Type: "erofs", Source: file})
		}
		return out
	}
	_, opts, err = start(t, map[string][]*types.Mount{"a": layers("a.erofs"), "b": layers("b.erofs")})
	require.NoError(t, err)
	require.Len(t, opts.Disks, 2)
	for i, name := range []string{"a.erofs", "b.erofs"} {
		data, err := os.ReadFile(opts.Disks[i].MountPath)
		require.NoError(t, err)
		assert.Contains(t, string(data), name)
	}
}

func TestSandboxRootfsAfterFailedStart(t *testing.T) {
	const disk = `[{"type":"ext4","source":"/rwlayer.img"}]`
	dir := t.TempDir()
	rootfs := NewSandboxRootfs(1)
	var opts []sandbox.Opt
	start := func(annotations map[string]string) error {
		data, err := json.Marshal(specs.Spec{Annotations: annotations})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o644))
		opts, err = SandboxStartOptions(false, rootfs)(context.Background(), dir)
		return err
	}
	attached := func(id string) bool {
		_, ok, err := rootfs.guestMounts(id, nil)
		require.NoError(t, err)
		return ok
	}

	require.Error(t, start(map[string]string{rootfsAnnotation + "a": disk, rootfsAnnotation + "b": "[]"}))
	assert.False(t, attached("a"))

	require.NoError(t, start(map[string]string{rootfsAnnotation + "a": disk}))
	assert.True(t, attached("a"))
	require.NoError(t, start(map[string]string{rootfsAnnotation + "c": disk}))
	assert.False(t, attached("a"))
	assert.True(t, attached("c"))

	// The next start can have other layers for the same container.
	for _, name := range []string{"old.erofs", "new.erofs"} {
		file := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(file, make([]byte, 4096), 0o644))
		layers, err := json.Marshal(slices.Repeat([]*types.Mount{{Type: "erofs", Source: file}}, gptLayerThreshold+1))
		require.NoError(t, err)
		require.NoError(t, start(map[string]string{rootfsAnnotation + "web": string(layers)}))
		var out sandbox.Options
		for _, o := range opts {
			o(&out)
		}
		data, err := os.ReadFile(out.Disks[0].MountPath)
		require.NoError(t, err)
		assert.Contains(t, string(data), name)
	}

	require.NoError(t, os.Remove(filepath.Join(dir, "config.json")))
	_, err := SandboxStartOptions(false, rootfs)(context.Background(), dir)
	require.NoError(t, err)
	assert.False(t, attached("c"))
}

// The bundle belongs to whoever made it, who can keep the disks themselves in there.
func TestSandboxRootfsKeepsBundle(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "disks", "web", "layer.erofs")
	kept := map[string]string{
		image: strings.Repeat("\x00", 4096),
		filepath.Join(dir, "disks", "web", "merged_fs_gpt.vmdk"): "not ours",
		filepath.Join(dir, "disks-", "rwlayer.img"):              "not ours",
		filepath.Join(dir, "notes"):                              "not ours",
	}
	for name, data := range kept {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
		require.NoError(t, os.WriteFile(name, []byte(data), 0o644))
	}
	layers, err := json.Marshal(slices.Repeat([]*types.Mount{{Type: "erofs", Source: image}}, gptLayerThreshold+1))
	require.NoError(t, err)

	rootfs := NewSandboxRootfs(1)
	// start returns how many entries the bundle has.
	start := func(annotations map[string]string) (int, error) {
		data, err := json.Marshal(specs.Spec{Annotations: annotations})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o644))
		_, startErr := SandboxStartOptions(false, rootfs)(context.Background(), dir)
		for name, want := range kept {
			data, err := os.ReadFile(name)
			require.NoError(t, err)
			require.Equal(t, want, string(data), name)
		}
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		return len(entries), startErr
	}

	own, err := start(nil)
	require.NoError(t, err)
	// What a start creates is removed when it fails, or by the next one.
	for range 2 {
		n, err := start(map[string]string{rootfsAnnotation + "web": string(layers), rootfsAnnotation + "../x": string(layers)})
		require.NoError(t, err)
		assert.Equal(t, own+2, n)
		n, err = start(map[string]string{rootfsAnnotation + "web": string(layers), rootfsAnnotation + "x": "[]"})
		require.Error(t, err)
		assert.Equal(t, own, n)
	}
}

func TestRefuseBlockVolumes(t *testing.T) {
	b := &bundle.Bundle{Spec: specs.Spec{Mounts: []specs.Mount{
		{Type: "bind", Destination: "/a"},
		{Type: "ext4", Destination: "/c", Options: []string{"rbind"}},
	}}}
	require.NoError(t, refuseBlockVolumes(context.Background(), b))
	b.Spec.Mounts = append(b.Spec.Mounts, specs.Mount{Type: "ext4", Destination: "/b"})
	assert.ErrorIs(t, refuseBlockVolumes(context.Background(), b), errdefs.ErrNotImplemented)
}

func TestSandboxVolumeMounterFindsBindMounts(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for _, m := range []specs.Mount{
		{Type: "bind", Source: missing},
		{Type: "none", Source: missing, Options: []string{"rbind"}},
		{Type: "ext4", Source: missing, Options: []string{"bind"}},
	} {
		b := &bundle.Bundle{Spec: specs.Spec{Mounts: []specs.Mount{m}}}
		assert.ErrorIs(t, (&sandboxVolumeMounter{}).FromBundle(context.Background(), b), os.ErrNotExist, m.Type)
	}
}
