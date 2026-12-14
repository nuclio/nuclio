/*
Copyright 2023 The Nuclio Authors.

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

package common

type ReusedMessage string

const (
	UnexpectedTerminationChildProcess ReusedMessage = "Unexpected termination of child process"
	WorkDirectoryDoesNotExist         ReusedMessage = "Work directory does not exist"
	WorkDirectoryExpectedBeString     ReusedMessage = "Work directory is expected to be string"
	FailedReadFromEventConnection     ReusedMessage = "Failed to read from event connection"
	FailedReadFromControlConnection   ReusedMessage = "Failed to read from control connection"
	FailedReadControlMessage          ReusedMessage = "Failed to read control message"
)

type FunctionStateMessage string

const (
	FunctionStateMessageUnhealthy FunctionStateMessage = "Function is not healthy"
)

// Nuclio Labels

const NuclioLabelKeyPrefix = "nuclio.io/"

const NuclioResourceLabelKeyProjectName = "nuclio.io/project-name"
const NuclioResourceLabelKeyTrustedIssuer = "nuclio.io/trusted-issuer"
const NuclioResourceLabelKeyFunctionName = "nuclio.io/function-name"
const NuclioResourceLabelKeyCanaryFunctionName = "nuclio.io/canary-function-name"
const NuclioResourceLabelKeyApiGatewayName = "nuclio.io/apigateway-name"
const NuclioResourceLabelKeyVolumeName = "nuclio.io/volume-name"
const NuclioLabelKeyFunctionVersion = "nuclio.io/function-version"
const NuclioLabelKeyClass = "nuclio.io/class"
const NuclioLabelKeyApp = "nuclio.io/app"
const NuclioLabelKeyComponent = "nuclio.io/component"
const NuclioLabelKeyFunctionCronTriggerName = "nuclio.io/function-cron-trigger-name"
const NuclioLabelKeyFunctionCronJobPod = "nuclio.io/function-cron-job-pod"

// NuclioLabelKeyMigrationPrefix prefixes the labels recording which one-time CRD migrations already ran on
// a resource. Labels and not annotations, so a migration can list only the resources it has not marked yet.
const NuclioLabelKeyMigrationPrefix = NuclioLabelKeyPrefix + "migration-"

// NuclioLabelKeyMigrationFunctionAuth marks a CRD as already migrated to function-level authentication.
const NuclioLabelKeyMigrationFunctionAuth = NuclioLabelKeyMigrationPrefix + "function-auth"
const NuclioLabelValueMigrationApplied = "true"

// Kubernetes well-known labels, and the values Nuclio sets on them

const KubernetesLabelKeyComponent = "app.kubernetes.io/component"
const NuclioLabelValueFunctionComponent = "nuclio-function"

// Nuclio Annotations

const NuclioAnnotationKeyVersion = "nuclio.io/version"

// NuclioAnnotationKeyDefaultFunctionPodLabels lists the platform default pod label keys added to a function
// deployment's pod template, so they can be removed or changed once the defaults change
const NuclioAnnotationKeyDefaultFunctionPodLabels = "nuclio.io/default-function-pod-labels"

// NuclioAnnotationKeyReadinessTimeoutSeconds holds a function's resolved readiness timeout on its deployment, so
// external monitoring can tell a function that is still starting from one that failed to start
const NuclioAnnotationKeyReadinessTimeoutSeconds = "nuclio.io/readiness-timeout-seconds"

// KubernetesDomainLevelMaxLength DNS domain level limitation is 63 chars
// https://en.wikipedia.org/wiki/Subdomain#Overview
const KubernetesDomainLevelMaxLength = 63

const (
	AutoPlatformName  = "auto"
	KubePlatformName  = "kube"
	LocalPlatformName = "local"
)

const RestoreConfigFromSecretEnvVar = "NUCLIO_RESTORE_FUNCTION_CONFIG_FROM_SECRET"

const FunctionConfigFileName = "function.yaml"

const DefaultIngressHostTemplate = "@nuclio.fromDefault"

const FunctionTagLatest = "latest"

const FunctionContainerName = "nuclio"

const AnnotationKubectlDefaultContainer = "kubectl.kubernetes.io/default-container"

// Runtime identifiers
const (
	RuntimeShell      = "shell"
	RuntimeGolang     = "golang"
	RuntimePython     = "python"
	RuntimePython310  = "python:3.10"
	RuntimePython311  = "python:3.11"
	RuntimePython312  = "python:3.12"
	RuntimeNodejs     = "nodejs"
	RuntimeJava       = "java"
	RuntimeRuby       = "ruby"
	RuntimeDotnetcore = "dotnetcore"
)
