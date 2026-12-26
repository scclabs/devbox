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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// OperationType selects the one-shot administrative operation executed on a DevBox.
// +kubebuilder:validation:Enum=Restart;ResetRootDisk;Rebase;RestoreRootDisk;Snapshot
type OperationType string

const (
	OperationTypeRestart         OperationType = "Restart"
	OperationTypeResetRootDisk   OperationType = "ResetRootDisk"
	OperationTypeRebase          OperationType = "Rebase"
	OperationTypeRestoreRootDisk OperationType = "RestoreRootDisk"
	OperationTypeSnapshot        OperationType = "Snapshot"
)

// OperationPhase is the lifecycle phase of a DevBoxOperation.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type OperationPhase string

const (
	OperationPhasePending   OperationPhase = "Pending"
	OperationPhaseRunning   OperationPhase = "Running"
	OperationPhaseSucceeded OperationPhase = "Succeeded"
	OperationPhaseFailed    OperationPhase = "Failed"
)

// DevBoxOperationSpec defines one immutable, auditable operation against a
// DevBox. Splitting imperative operations into their own resource keeps the
// DevBox spec declarative and lets clusters gate permissions separately from
// routine editing.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="DevBoxOperation spec is immutable"
// +kubebuilder:validation:XValidation:rule="self.type == 'Rebase' || !has(self.targetImage) || size(self.targetImage) == 0",message="targetImage is only allowed when type is Rebase"
// +kubebuilder:validation:XValidation:rule="self.type == 'RestoreRootDisk' ? (has(self.snapshotName) && size(self.snapshotName) > 0) : (self.type == 'Snapshot' || !has(self.snapshotName) || size(self.snapshotName) == 0)",message="snapshotName is required when type is RestoreRootDisk, optional when type is Snapshot, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.type == 'Snapshot' || !has(self.consistency) || size(self.consistency) == 0",message="consistency is only allowed when type is Snapshot"
type DevBoxOperationSpec struct {
	// devBoxName is the target DevBox in this namespace.
	// +kubebuilder:validation:MinLength=1
	DevBoxName string `json:"devBoxName"`

	// type selects the operation: Restart replaces the Pod of a Running/Failed
	// DevBox while preserving the root disk; ResetRootDisk permanently deletes
	// the persistent root disk claim (<name>-rootdisk) and any persistent Docker
	// data disk claim (<name>-docker) of a Stopped or Failed DevBox; Rebase clears
	// upper/ onto targetImage on the next start, restarting a running DevBox right
	// away; RestoreRootDisk replaces the root disk of a Stopped or Failed DevBox
	// with a new PVC provisioned from snapshotName; Snapshot creates a named
	// VolumeSnapshot of the DevBox root disk for backup or CoW cloning.
	Type OperationType `json:"type"`

	// targetImage is the base image reference for a Rebase operation. When
	// omitted on Rebase, the target DevBox's current spec.image is re-resolved.
	// +optional
	TargetImage string `json:"targetImage,omitempty"`

	// snapshotName is the same-namespace VolumeSnapshot to restore when type is
	// RestoreRootDisk, or an optional explicit name for the created VolumeSnapshot
	// when type is Snapshot.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	SnapshotName string `json:"snapshotName,omitempty"`

	// consistency selects the snapshot consistency strategy (Sync, Freeze, or
	// OfflineOnly) when type is Snapshot. Defaults to Sync in the controller
	// when omitted.
	// +optional
	Consistency CommitConsistency `json:"consistency,omitempty"`

	// ttlSecondsAfterFinished automatically deletes this DevBoxOperation once it
	// has been in a terminal phase (Succeeded or Failed) for the given seconds.
	// Omitted disables automatic cleanup.
	// +optional
	// +kubebuilder:validation:Minimum=0
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`
}

// DevBoxOperationStatus defines the observed state of DevBoxOperation.
type DevBoxOperationStatus struct {
	// observedGeneration is the last spec generation the controller reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// phase is the lifecycle phase of the operation.
	// +optional
	Phase OperationPhase `json:"phase,omitempty"`

	// message explains the current phase or failure.
	// +optional
	Message string `json:"message,omitempty"`

	// snapshotName records the created VolumeSnapshot name when type is Snapshot.
	// +optional
	SnapshotName string `json:"snapshotName,omitempty"`

	// startTime is when the controller began executing the operation.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// completionTime is when the operation reached a terminal phase.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// conditions represent the current state of the DevBoxOperation resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// DevBoxOperation is the Schema for the devboxoperations API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=dboxop
// +kubebuilder:printcolumn:name="DevBox",type=string,JSONPath=`.spec.devBoxName`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Snapshot",type=string,JSONPath=`.status.snapshotName`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DevBoxOperation struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of DevBoxOperation
	// +required
	Spec DevBoxOperationSpec `json:"spec"`

	// status defines the observed state of DevBoxOperation
	// +optional
	Status DevBoxOperationStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// DevBoxOperationList contains a list of DevBoxOperation
type DevBoxOperationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DevBoxOperation `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &DevBoxOperation{}, &DevBoxOperationList{})
		return nil
	})
}
