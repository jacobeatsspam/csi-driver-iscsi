/*
Copyright 2026 The Kubernetes Authors.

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

package iscsi

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/mount"
)

func TestControllerExpandVolume(t *testing.T) {
	ctx := t.Context()
	controller, backend := testController()
	cs := NewControllerServer(&driver{targetd: controller})
	created, err := cs.CreateVolume(ctx, createRequest())
	if err != nil {
		t.Fatal(err)
	}
	id := created.Volume.VolumeId
	const mib = 1 << 20
	req := &csi.ControllerExpandVolumeRequest{VolumeId: id, CapacityRange: &csi.CapacityRange{RequiredBytes: 65 * mib}}
	for _, min := range []int64{64*mib + 1, 65 * mib, 68 * mib, 64 * mib} {
		req.CapacityRange.RequiredBytes = min
		res, err := cs.ControllerExpandVolume(ctx, req)
		if err != nil || !res.GetNodeExpansionRequired() || res.GetCapacityBytes() != 68*mib || backend.resizeCalls != 1 {
			t.Fatalf("min=%d: response %v, err %v, resize calls %d", min, res, err, backend.resizeCalls)
		}
	}
	for _, tc := range []struct {
		name string
		r    *csi.CapacityRange
		want codes.Code
	}{
		{"missing", nil, codes.InvalidArgument},
		{"empty", &csi.CapacityRange{}, codes.InvalidArgument},
		{"negative", &csi.CapacityRange{RequiredBytes: -1}, codes.InvalidArgument},
		{"inverted", &csi.CapacityRange{RequiredBytes: 2, LimitBytes: 1}, codes.InvalidArgument},
		{"shrink", &csi.CapacityRange{LimitBytes: 64 * mib}, codes.OutOfRange},
		{"rounding exceeds limit", &csi.CapacityRange{RequiredBytes: 69 * mib, LimitBytes: 69 * mib}, codes.OutOfRange},
		{"capacity exhausted", &csi.CapacityRange{RequiredBytes: 1 << 41}, codes.OutOfRange},
		{"KiB rounding overflow", &csi.CapacityRange{RequiredBytes: math.MaxInt64}, codes.OutOfRange},
		{"KiB rounding exceeds limit", &csi.CapacityRange{RequiredBytes: 68*mib + 1, LimitBytes: 68*mib + 1}, codes.OutOfRange},
		{"limit only", &csi.CapacityRange{LimitBytes: 72 * mib}, codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req.CapacityRange = tc.r
			_, err := cs.ControllerExpandVolume(ctx, req)
			if status.Code(err) != tc.want || backend.resizeCalls != 1 {
				t.Fatalf("err %v, resize calls %d", err, backend.resizeCalls)
			}
		})
	}

	req.CapacityRange = &csi.CapacityRange{RequiredBytes: 69 * mib, LimitBytes: 72 * mib}
	res, err := cs.ControllerExpandVolume(ctx, req)
	if err != nil || res.GetCapacityBytes() != 72*mib || backend.resizeCalls != 2 {
		t.Fatalf("bounded growth: %v, %v", res, err)
	}
	req.CapacityRange = &csi.CapacityRange{RequiredBytes: 128 * mib}
	req.VolumeCapability = testCapability()
	req.VolumeCapability.GetMount().FsType = "xfs"
	if _, err := cs.ControllerExpandVolume(ctx, req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("wrong filesystem: %v", err)
	}
	req.VolumeCapability = nil
	for key, vol := range backend.volumes {
		vol.UUID = "replacement"
		backend.volumes[key] = vol
		if _, err := cs.ControllerExpandVolume(ctx, req); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("replacement: %v", err)
		}
		delete(backend.volumes, key)
	}
	if _, err := cs.ControllerExpandVolume(ctx, req); status.Code(err) != codes.NotFound || backend.resizeCalls != 2 {
		t.Fatalf("missing volume: %v, resize calls %d", err, backend.resizeCalls)
	}
}

func TestExpandFilesystemCapability(t *testing.T) {
	for _, volumeFS := range []string{"xfs", "btrfs"} {
		t.Run(volumeFS, func(t *testing.T) {
			controller, _ := testController()
			create := createRequest()
			create.VolumeCapabilities[0].GetMount().FsType = volumeFS
			volume, err := controller.createVolume(t.Context(), create)
			if err != nil {
				t.Fatal(err)
			}
			req := &csi.ControllerExpandVolumeRequest{VolumeId: volume.Volume.VolumeId, CapacityRange: &csi.CapacityRange{RequiredBytes: 400 << 20}, VolumeCapability: testCapability()}
			target := mount.MountPoint{Type: volumeFS, Opts: []string{"rw"}}
			for _, fs := range []string{"", volumeFS, "ext4"} {
				req.VolumeCapability.GetMount().FsType = fs
				want := codes.OK
				if fs == "ext4" {
					want = codes.InvalidArgument
				}
				if _, err := controller.expandVolume(t.Context(), req); status.Code(err) != want {
					t.Fatalf("controller: fs=%q, got %v, want %v", fs, err, want)
				}
				if err := checkExpansionMount(target, policyHash(volumeFS), req.VolumeCapability); status.Code(err) != want {
					t.Fatalf("node: fs=%q, got %v, want %v", fs, err, want)
				}
			}
			if err := checkExpansionMount(target, policyHash("ext4"), nil); status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("accepted unexpected mounted filesystem: %v", err)
			}
			target.Opts = []string{"ro"}
			if err := checkExpansionMount(target, policyHash(volumeFS), nil); status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("accepted read-only mount: %v", err)
			}
		})
	}
}

func TestExpansionCapabilities(t *testing.T) {
	for _, d := range []*driver{{}, {dynamicNode: true}, {targetd: &targetdController{}}} {
		identity, err := NewDefaultIdentityServer(d).GetPluginCapabilities(t.Context(), &csi.GetPluginCapabilitiesRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var online, controller bool
		for _, cap := range identity.Capabilities {
			online = online || cap.GetVolumeExpansion().GetType() == csi.PluginCapability_VolumeExpansion_ONLINE
			controller = controller || cap.GetService().GetType() == csi.PluginCapability_Service_CONTROLLER_SERVICE
		}
		if online != (d.dynamicNode || d.targetd != nil) || controller == d.dynamicNode {
			t.Fatalf("incorrect plugin capabilities: %v", identity)
		}
		node, err := NewNodeServer(d).NodeGetCapabilities(t.Context(), &csi.NodeGetCapabilitiesRequest{})
		if err != nil || (node.Capabilities[0].GetRpc().GetType() == csi.NodeServiceCapability_RPC_EXPAND_VOLUME) != d.dynamicNode {
			t.Fatalf("node capabilities: %v, %v", node, err)
		}
	}
}

func TestNodeExpandRequest(t *testing.T) {
	ctx := t.Context()
	ns := NewNodeServer(&driver{})
	req := &csi.NodeExpandVolumeRequest{VolumeId: "static", VolumePath: t.TempDir()}
	if _, err := ns.NodeExpandVolume(ctx, req); status.Code(err) != codes.Unimplemented {
		t.Fatal(err)
	}
	ns.Driver.dynamicNode = true
	if _, err := ns.NodeExpandVolume(ctx, req); status.Code(err) != codes.NotFound {
		t.Fatal(err)
	}
	req.VolumeId = "td1_missing"
	if _, err := ns.NodeExpandVolume(ctx, req); status.Code(err) != codes.NotFound {
		t.Fatal(err)
	}
	req.VolumePath = "relative"
	if _, err := ns.NodeExpandVolume(ctx, req); status.Code(err) != codes.NotFound {
		t.Fatal(err)
	}
	req.VolumePath = ""
	if _, err := ns.NodeExpandVolume(ctx, req); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	req.VolumePath = "/mount"
	req.VolumeId = "../escape"
	if _, err := ns.NodeExpandVolume(ctx, req); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
}

func TestGrowFilesystem(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CALLS", filepath.Join(dir, "calls"))
	for name, script := range map[string]string{
		"blockdev":   `test "$1 $2" = "--getsize64 /dev/sdb" && echo 4096`,
		"resize2fs":  `echo "$*" >> "$CALLS"; test "$1" = /dev/sdb`,
		"btrfs":      `echo "$*" >> "$CALLS"; test "$*" = "filesystem resize max /mnt/pvc"`,
		"xfs_growfs": `echo "$*" >> "$CALLS"; test "$1 $2" = "-d /mnt/pvc"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		fs   string
		r    *csi.CapacityRange
		want codes.Code
	}{
		{"ext4", &csi.CapacityRange{RequiredBytes: 8192}, codes.Unavailable},
		{"xfs", &csi.CapacityRange{LimitBytes: 2048}, codes.OutOfRange},
		{"ext4", &csi.CapacityRange{RequiredBytes: 4096}, codes.OK},
		{"xfs", nil, codes.OK},
		{"btrfs", nil, codes.OK},
		{"unknown", nil, codes.FailedPrecondition},
	} {
		res, err := growFilesystem(t.Context(), "/dev/sdb", "/mnt/pvc", tc.fs, tc.r)
		if status.Code(err) != tc.want || (err == nil && res.GetCapacityBytes() != 4096) {
			t.Fatalf("%s: response %v, err %v", tc.fs, res, err)
		}
	}
	calls, err := os.ReadFile(os.Getenv("CALLS"))
	if err != nil || string(calls) != "/dev/sdb\n-d /mnt/pvc\nfilesystem resize max /mnt/pvc\n" {
		t.Fatalf("unexpected grow commands %q: %v", calls, err)
	}
	if _, err := growFilesystem(t.Context(), "/dev/sdb", "/wrong", "xfs", nil); status.Code(err) != codes.Internal {
		t.Fatalf("failed xfs_growfs: %v", err)
	}
}
