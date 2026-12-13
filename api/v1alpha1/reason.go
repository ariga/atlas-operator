// Copyright 2025 The Atlas Operator Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package v1alpha1

const (
	// ReasonReconciling represents for the reconciliation is in progress.
	ReasonReconciling = "Reconciling"
	// ReasonGettingDevDB represents the reason for getting the dev database.
	ReasonGettingDevDB = "GettingDevDB"
	// ReasonWhoAmI represents the reason for getting the current user via Atlas CLI
	ReasonWhoAmI = "WhoAmI"
	// ReasonApplyingMigration represents the reason for applied a schema/migration resource successfully.
	ReasonApplied = "Applied"
	// ReasonApprovalPending represents the reason for the approval is pending.
	ReasonApprovalPending = "ApprovalPending"
	// ReasonCreatingAtlasClient represents the reason for creating an Atlas client.
	ReasonCreatingAtlasClient = "CreatingAtlasClient"
	// ReasonCreatingWorkingDir represents the reason for creating a working directory.
	ReasonCreatingWorkingDir = "CreatingWorkingDir"
	// ReasonLogin represents the reason for logging in to Atlas.
	ReasonLogin = "Login"
	// ReasonReadingMigrationData represents the reason for getting the data of an AtlasMigration resource.
	ReasonReadingMigrationData = "ReadingMigrationData"
	// ReasonMigrating represents the reason for migrating a database.
	ReasonMigrating = "Migrating"
	// ReasonStoringDirState represents the reason for storing the state of an AtlasMigration resource.
	ReasonStoringDirState = "StoringDirState"
	// ReasonDriftDetected represents the reason for the pre-apply drift check blocking a migration.
	ReasonDriftDetected = "DriftDetected"
	// ReasonChecked represents the reason for a completed drift check.
	ReasonChecked = "Checked"
	// ReasonNoDrift represents the reason for a drift check that found no drift.
	ReasonNoDrift = "NoDrift"
	// ReasonCheckFailed represents the reason for a drift check that could not be completed.
	ReasonCheckFailed = "CheckFailed"
	// ReasonTargetNotFound represents the reason for a missing target resource.
	ReasonTargetNotFound = "TargetNotFound"
	// ReasonTargetNotReady represents the reason for a target resource that is mid-apply.
	ReasonTargetNotReady = "TargetNotReady"
	// ReasonSuspended represents the reason for a suspended resource.
	ReasonSuspended = "Suspended"
	// ReasonNoMigrationHistory represents the reason for a database with no applied migrations.
	ReasonNoMigrationHistory = "NoMigrationHistory"
	// Reasons of the AtlasSecurityScan conditions. Their messages are fixed text:
	// CLI and driver output never reaches a condition or an Event.
	ReasonScanning             = "Scanning"
	ReasonScanned              = "Scanned"
	ReasonRetrying             = "Retrying"
	ReasonScanFailed           = "ScanFailed"
	ReasonLoginFailed          = "LoginFailed"
	ReasonCLIError             = "CLIError"
	ReasonReadingInputs        = "ReadingInputs"
	ReasonStoringReport        = "StoringReport"
	ReasonBackoffLimitExceeded = "BackoffLimitExceeded"
	ReasonInvalidSchedule      = "InvalidSchedule"
	ReasonInvalidTimeZone      = "InvalidTimeZone"
	ReasonInvalidTarget        = "InvalidTarget"
	ReasonNotScanned           = "NotScanned"
	ReasonNoThreshold          = "NoThreshold"
	ReasonWithinPolicy         = "WithinPolicy"
	ReasonPolicyViolated       = "PolicyViolated"
	ReasonReportStale          = "ReportStale"
	// ReasonRunnerServiceAccountNotAllowed represents the reason for a runner
	// ServiceAccount that does not carry the label allowing runner pods to use it.
	ReasonRunnerServiceAccountNotAllowed = "RunnerServiceAccountNotAllowed"
	// ReasonRunnerFailed represents the reason for a runner pod that ended without
	// reporting a valid result.
	ReasonRunnerFailed = "RunnerFailed"
	// ReasonCreatingRunner represents the reason for an error creating the Job of a run.
	ReasonCreatingRunner = "CreatingRunner"
	// Event-only reasons of the AtlasSecurityScan controller.
	EventTriggerNotFound = "TriggerNotFound"
	EventMissedSchedule  = "MissedSchedule"
	EventScanWarning     = "ScanWarning"
	EventResumed         = "Resumed"
)

// isFailedReason returns true if the given reason is a failed reason.
func isFailedReason(reason string) bool {
	switch reason {
	case ReasonReconciling, ReasonGettingDevDB, ReasonApprovalPending:
		return false
	default:
		return true
	}
}
