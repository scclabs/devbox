/*
Copyright 2026 scclabs.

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

package controller

// Storage classes and snapshot classes used by the bz1-dev1 cluster fixtures.
const (
	testStorageClassNVMe  = "block-nvme"
	testStorageClassVast  = "block-vast-cs"
	testSnapshotClassRBD  = "csi-rbdplugin-snapclass"
	testSnapshotClassVast = "vast-snapshot-cs"
	testDevBoxImage       = "pytorch/pytorch:2.4.0-cuda12.4-cudnn9-devel"
	testCommitRepository  = "registry.example.com/team/my-devbox"
	testVolumeSize        = "50Gi"
	testBoolTrue          = "true"

	// InstanceType flavor fixture values shared by the unit and envtest specs.
	testFlavorCPU          = int64(32)
	testFlavorMemory       = "256Gi"
	testFlavorGPUType      = "h100"
	testFlavorSharedMemory = "64Gi"
	testFlavorPoolKey      = "scclabs.dev/pool"
	testFlavorPool         = "bare-metal"
	testMaintenanceTaint   = "maintenance"
	testFlavorTaintKey     = "gpu"
	testShmQuarter         = "0.25"

	// instanceTypeSpecKey* are the InstanceType spec map keys under test.
	instanceTypeSpecKeyCPU              = "cpu"
	instanceTypeSpecKeyMemory           = "memory"
	instanceTypeSpecKeyGPU              = "gpu"
	instanceTypeSpecKeyRDMA             = "rdma"
	instanceTypeSpecKeyEphemeralStorage = "ephemeralStorage"
	instanceTypeSpecKeyEffect           = "effect"
	instanceTypeSpecKeyKey              = "key"
	instanceTypeSpecKeyOperator         = "operator"
	testFlavorEphemeralStorage          = "200Gi"

	// Shared profile, token, and placeholder names used across controller tests.
	testProfileInternal = "internal"
	testProfilePublic   = "public"
	testProfileMain     = "main"
	testRestartToken    = "2026-12-01T18:00:00Z"
	testMissingName     = "does-not-exist"
)
