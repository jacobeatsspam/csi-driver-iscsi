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
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	iscsiLib "github.com/kubernetes-csi/csi-driver-iscsi/pkg/iscsilib"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/mount"
)

func (ns *nodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	if !ns.Driver.dynamicNode {
		return nil, status.Error(codes.Unimplemented, "expansion requires targetd mode")
	}
	id := req.GetVolumeId()
	if !validVolumeID(id) || req.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume ID and volume path are required")
	}
	if r := req.GetCapacityRange(); r != nil {
		if err := validateCapacityRange(r); err != nil {
			return nil, err
		}
	}
	if cap := req.GetVolumeCapability(); cap != nil {
		if err := validateCapabilities([]*csi.VolumeCapability{cap}); err != nil {
			return nil, err
		}
	}
	if !strings.HasPrefix(id, "td1_") {
		return nil, status.Error(codes.NotFound, "volume is not managed by targetd")
	}
	iscsiOperations.Lock()
	defer iscsiOperations.Unlock()
	conn, err := iscsiLib.GetConnectorFromFile(getIscsiInfoPath(id))
	if os.IsNotExist(err) {
		return nil, status.Error(codes.NotFound, "volume is not published on this node")
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read iSCSI connection: %v", err)
	}
	if !filepath.IsAbs(req.VolumePath) {
		return nil, status.Error(codes.InvalidArgument, "volume path must be absolute")
	}
	parts := strings.Split(id, "_")
	if len(parts) != 8 || parts[3] != "csitd" || conn.VolumeName != id || conn.VolumeUUID != parts[7] || !safeTargetdID.MatchString(conn.VolumeUUID) {
		return nil, status.Error(codes.FailedPrecondition, "volume ID and connection record do not match")
	}
	if err := validateAttachedDevices(conn, "/dev"); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err := verifyVolumeSerial(conn.Devices, conn.VolumeUUID, hostDeviceSerial); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	device := conn.MountTargetDevice.GetPath()
	target, err := mountedTarget(req.VolumePath, device)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err := checkExpansionMount(target, parts[6], req.GetVolumeCapability()); err != nil {
		return nil, err
	}
	for _, path := range conn.Devices {
		if err := path.Rescan(); err != nil {
			return nil, status.Errorf(codes.Internal, "rescan %s: %v", path.Name, err)
		}
	}
	if conn.IsMultipathEnabled() {
		if err := iscsiLib.ResizeMultipathDevice(conn.MountTargetDevice); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	return growFilesystem(ctx, device, target.Path, target.Type, req.CapacityRange)
}

func checkExpansionMount(target mount.MountPoint, policy string, cap *csi.VolumeCapability) error {
	if _, ok := targetdMinimumBytes[target.Type]; !ok || policyHash(target.Type) != policy || slices.Contains(target.Opts, "ro") {
		return status.Error(codes.FailedPrecondition, "expansion requires the volume's writable filesystem")
	}
	if fs := cap.GetMount().GetFsType(); fs != "" && fs != target.Type {
		return status.Error(codes.InvalidArgument, "volume filesystem does not match capability")
	}
	return nil
}

func growFilesystem(ctx context.Context, device, path, fs string, r *csi.CapacityRange) (*csi.NodeExpandVolumeResponse, error) {
	output, err := exec.CommandContext(ctx, "blockdev", "--getsize64", device).Output()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read capacity of %s: %v", device, err)
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64)
	if err != nil || size <= 0 {
		return nil, status.Error(codes.Internal, "invalid block device size")
	}
	if size < r.GetRequiredBytes() {
		return nil, status.Error(codes.Unavailable, "expanded capacity is not visible on the node")
	}
	if limit := r.GetLimitBytes(); limit > 0 && size > limit {
		return nil, status.Error(codes.OutOfRange, "device exceeds capacity limit")
	}
	var cmd *exec.Cmd
	switch fs {
	case "ext4":
		cmd = exec.CommandContext(ctx, "resize2fs", device)
	case "xfs":
		cmd = exec.CommandContext(ctx, "xfs_growfs", "-d", path)
	case "btrfs":
		cmd = exec.CommandContext(ctx, "btrfs", "filesystem", "resize", "max", path)
	default:
		return nil, status.Error(codes.FailedPrecondition, "unsupported filesystem")
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		return nil, status.Errorf(codes.Internal, "grow %s filesystem: %v: %s", fs, err, strings.TrimSpace(string(output)))
	}
	return &csi.NodeExpandVolumeResponse{CapacityBytes: size}, nil
}
