# Configuring a Platform

## In This Document
- [Overview](#overview)
- [Creating a platform configuration in Kubernetes](#creating-a-platform-configuration-in-kubernetes)
- [Configuration elements](#configuration-elements)
- [Function Authentication (`authentication`)](#authentication)
- [Default function pod labels (`kube.defaultFunctionPodLabels`)](#default-function-pod-labels)
- [Base Images (`baseImages`)](#base-images-baseimages)

### Overview

Function configuration carries information about the specific function (how it's triggered, the runtime type, etc.) whereas a platform configuration carries information about the platform on which functions are run. For example, where should the function log to? What sort of metric mechanism is in place? Which port should the function listen on for health checks? 

While this could theoretically be passed in the function configuration, it would make configuration updates a complex task of regenerating the configuration for all provisioned functions. The platform configuration is therefore stored separately, shared amongst all functions that share a platform.

> **Note:** A "platform" could be a cluster or any sub resource of that cluster like a namespace. If, for example, you have a namespace per tenant, you configure logging, metrics, etc. differently for each tenant

### Creating a platform configuration in Kubernetes

In Kubernetes, a platform configuration is stored as a ConfigMap named `platform-config` in the namespace of the function. For example, to create a ConfigMap in the "nuclio" namespace from a local file called `platform.yaml`, run the following from a command line:
```sh
kubectl create configmap platform-config  --namespace nuclio --from-file platform.yaml
```

<a id="config-elements"></a>
## Configuration elements

<a id="logger-supported-log-sinks"></a>
### Log sinks (`logger`)

Configuring where a function logs to is a two step process. First, you create a named logger sink and provide it with configuration. Then, you reference this logger sink at the desired scope with a given log level. Scopes include the following:

- **System logging** - This is where logs from services like the controller, the dashboard, etc. are shipped to
- **Function logging** - Unless overridden per function, this is where the function logs are shipped to
- **A specific function** - An optional override per function, allowing specific functions to ship elsewhere than the platform function logger

Let's say you want to ship all function logs and only warning/error logs from the system to Azure App Insights. However, you want all system logs to also go to `stdout`. Your `logger` section in the `platform.yaml` would look like this:

```yaml
logger:
  sinks:
    myStdoutLogger:
      kind: stdout
    myAppInsightsLogger:
      kind: appinsights
      attributes:
        instrumentationKey: something
        maxBatchSize: 512
        maxBatchInterval: 10s
  system:
  - level: debug
    sink: myStdoutLogger
  - level: warning
    sink: myAppInsightsLogger
  functions:
  - level: debug
    sink: myAppInsightsLogger
```

First, you declared the two sinks: `myStdoutLogger` and `myAppInsightsLogger`. Then, you bound `system:debug` (which catches all logs at the severity level and higher) to `myStdoutLogger`, and `system:warning`, `functions:debug` to `myAppInsightsLogger`.

<a id="supported-log-sinks"></a>
#### Supported log sinks

All log sinks support the following fields:

- `kind` - The kind of output
- `url` - The URL at which the sink resides
- `attributes` - Kind specific attributes

<a id="log-sink-stdout"></a>
##### Standard output (`stdout`)

The standard output sink currently does not support any specific attributes.

<a id="log-sink-appinsights"></a>
##### Azure Application Insights (`appinsights`)

- `attributes.instrumentationKey` - The instrumentation key from Azure
- `attributes.maxBatchSize` - Max number of records to batch together before sending to Azure (defaults to 1024)
- `attributes.maxBatchInterval` - Time to wait for maxBatchSize records (valid time units are `ns`, `us` (or `µs`), `ms`, `s`, `m`, `h`), after which whatever is gathered will be sent towards Azure (defaults to `3s`)

<a id="metrics"></a>
### Metric sinks (`metrics`)

Metric sinks behave similarly to logger sinks in that first you declare a sink and then bind a scope to it. To illustrate with an example, if you would (for some reason) want all of your system metrics to be pulled by Prometheus whereas all function metrics pushed to a Prometheus push proxy, your `metrics` section in the `platform.yaml` would look like this:

```yaml
metrics:
  sinks:
    myPromPush:
      kind: prometheusPush
      url: http://prometheus-prometheus-pushgateway:9091
      attributes:
        jobName: myPushJob
        instanceName: myPushInstance
        interval: 10s
    myPromPull:
      kind: prometheusPull
      url: :8090
      attributes:
        jobName: myPullJob
        instanceName: myPullInstance
    myAppInsights:
      kind: appisights
      attributes:
        interval: 10s
        instrumentationKey: something
        maxBatchSize: 2048
        maxBatchInterval: 60s
  system:
  - myPromPull
  - myAppInsights
  functions:
  - myPromPush
```

<a id="supported-metric-sinks"></a>
#### Supported metric sinks

All metric sinks support the following fields:

- `kind` - The kind of output
- `url` - The URL at which the sink resides
- `attributes` - Kind specific attributes

<a id="metric-sink-prometheusPush"></a>
##### Prometheus push (`prometheusPush`)

- `url` - The URL at which the push proxy resides
- `attributes.jobName` - The Prometheus job name
- `attributes.instanceName` - The Prometheus instance name
- `attributes.interval` - A string holding the interval to which the push occurs such as `10s`, `1h` or `2h45m`.
    Valid time units are `ns`, `us` (or `µs`), `ms`, `s`, `m`, `h`

<a id="metric-sink-prometheusPull"></a>
##### Prometheus pull (`prometheusPull`)

- `url` - The URL at which the HTTP listener serves pull requests
- `attributes.jobName` - The Prometheus job name
- `attributes.instanceName` - The Prometheus instance name

<a id="metric-sink-appinsights"></a>
##### Azure Application Insights (`appinsights`)

- `attributes.interval` - A string holding the interval to which the push occurs such as `10s`, `1h` or `2h45m`. Valid time units are `ns`, `us` (or `µs`), `ms`, `s`, `m`, `h`
- `attributes.instrumentationKey` - The instrumentation key from Azure
- `attributes.maxBatchSize` - Max number of records to batch together before sending to Azure (defaults to 1024)
- `attributes.maxBatchInterval` - Time to wait for maxBatchSize records (valid time units are `ns`, `us` (or `µs`), `ms`, `s`, `m`, `h`), after which whatever is gathered will be sent towards Azure (defaults to `3s`)

<a id="webAdmin"></a>
### Webadmin (`webAdmin`)

Functions can optionally serve requests to get and update their configuration via HTTP. By default this is enabled at address `:8081` but can be overridden by the configuration:

- `enabled` - Whether or not to listen to requests. `true`, by default
- `listenAddress` - The address to listen on. `:8081`, by default

For example, the following configuration can be used listen on port `:10000`:

```yaml
webAdmin:
  listenAddress: :10000
```

<a id="healthCheck"></a>
### Health check (`healthCheck`)

An important part of the function life cycle is to verify its health via HTTP. By default this is enabled at address `:8082` but can be overridden by the configuration:

- `enabled` - Whether or not to listen to requests. `true`, by default
- `listenAddress` - The address to listen on. `:8082`, by default

For example, the following configuration disables responses to health checks:

```yaml
healthCheck:
  enabled: false
```

<a id="cronTriggerCreationMode"></a>
### Cron-trigger creation mode (`cronTriggerCreationMode`)

The `cronTriggerCreationMode` configuration field determines how to run Cron triggers:

- `"processor"` (default) - Run Cron triggers from the Nuclio processor.
- `"kube"` - **[Tech Preview]** Run Cron triggers as Kubernetes CronJobs; applicable only on Kubernetes platforms.

For example, the following configuration implements Cron triggers as Kubernetes CronJobs on a Kubernetes platform:
```yaml
cronTriggerCreationMode: "kube"
```

For more information, see the [Cron-trigger reference](../reference/triggers/cron.md).

<a id="authentication"></a>
### Function Authentication (`authentication`)

Function authentication enables the auth-proxy sidecar, which enforces authentication on function HTTP requests. When enabled, each function pod runs two containers: the **processor** (continues to listen on port 8080 on loopback, unchanged) and the **auth-proxy sidecar** (listens on port 6080, cluster-facing). The Kubernetes Service's targetPort is repointed from 8080 to 6080, so all incoming requests route through the auth-proxy first. The auth-proxy authenticates requests based on the `authenticationMode` configured in the function's HTTP trigger, then forwards approved requests to the processor on loopback.

**Note:** This is applicable only to Kubernetes deployments.

Configuration options:

- `functionAuthenticationEnabled` (bool, default: `false`) - Enable the auth-proxy sidecar injection and authentication enforcement for all function HTTP triggers.
- `authURL` (string, required when `functionAuthenticationEnabled: true`) - The URL of the authentication service endpoint that the auth-proxy calls to validate requests. This endpoint is called with the request details to determine if the request is authenticated.
- `signInURL` (string, required when `functionAuthenticationEnabled: true`) - The URL to which unauthenticated requests are redirected when the HTTP trigger's `authenticationMode` is set to `browser`. Typically points to a sign-in page or authentication UI.
- `authSidecarImage` (string, required when `functionAuthenticationEnabled: true`) - The container image URI for the auth-proxy sidecar. This image is automatically injected into each function pod running on Kubernetes. Example: `"nuclio/auth-proxy:latest"` or `"my-registry.example.com/nuclio/auth-proxy:v1.0.0"`.
- `allowedModes` (list of strings, optional) - Restricts which authentication modes are permitted for HTTP triggers on the platform. If not specified, the default modes are: `none`, `api`, `browser`, `basicAuth`. Example: `["none", "api"]` to allow only unauthenticated and API-level auth.
- `defaultMode` (string, optional, default: `none`) - The default authentication mode applied to HTTP triggers that do not explicitly set `authenticationMode`. Must be one of the allowed modes.
- `authURLRetries` (int, optional, default: `3`) - How many times the auth-proxy retries a call to `authURL` that was answered with `503`. Between retries it sleeps for the response's `Retry-After` value (in seconds), or 1 second if the header is missing or unparsable, capped at 5 seconds. If the auth service is still unavailable after the retries, the auth-proxy answers the client with `503` instead of `401`. Unset or negative values fall back to the default.

Example platform configuration with function authentication enabled:

```yaml
authentication:
  functionAuthenticationEnabled: true
  authURL: "https://auth-service.default.svc.cluster.local:8080/auth"
  signInURL: "https://auth-service.default.svc.cluster.local:8080/signin"
  authSidecarImage: "nuclio/auth-proxy:latest"
  allowedModes:
    - "none"
    - "api"
    - "browser"
  defaultMode: "api"
  authURLRetries: 3
```

After enabling authentication in the platform config, configure the desired authentication mode on individual functions using the HTTP trigger's `authenticationMode` attribute. See the [HTTP trigger reference](../reference/triggers/http.md#attributes) for available modes (`none`, `api`, `browser`, `basicAuth`) and configuration options.

The `/__internal/health` path is always allowed without authentication, so Kubernetes liveness and readiness probes work correctly even when authentication is enabled.

For scale-to-zero (DLX) deployments, the auth-proxy operates in **auth-only** mode, exposing only the `/auth` endpoint for the DLX to validate requests before scaling the function back up from zero replicas. The DLX uses the same `authURL` and `signInURL` values from the platform configuration to authenticate incoming requests.

Cron triggers that run as Kubernetes CronJobs (see [`cronTriggerCreationMode`](#cronTriggerCreationMode)) call the function through the auth-proxy too. When the function's HTTP trigger uses `api` or `browser` authentication, the CronJob pod runs as the cron trigger's `serviceAccount` attribute (see the [Cron-trigger reference](../reference/triggers/cron.md#attributes)), or as [`defaultCronTriggerServiceAccount`](#platform-configuration-options) if the attribute is not set.

For more information, see the [Architecture overview](../concepts/architecture.md#processor-architecture) and [Invoking Functions by Name with a Kubernetes Ingress](../concepts/k8s/function-ingress.md#authentication-and-ingress).

<a id="runtime"></a>
### Runtime (`runtime`)

The `runtime` sections allows you to configure various runtime related parameters. 
For example to define custom PyPI repository, add the following section:
```yaml
  runtime:
    python:
      buildArgs:
        PIP_INDEX_URL: "https://test.pypi.org/simple"
```

#### envFrom (`runtime.common.envFrom`)

`envFrom` is a configuration of [`[]v1.envFromSource`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.23/#envfromsource-v1-core) type 
which enables the specification of secrets/configMaps for propagation to all functions. Platform values take lower precedence 
compared to function config values, which can be specified in the function config spec under `envFrom` ([function configuration](../reference/function-configuration/function-configuration-reference.md) documentation).
```yaml
  envFrom:
    - secretRef:
        name: test-secret
```

<a id="sensitive-fields"></a>
### Sensitive fields

Nuclio resources (currently function configuration and api gateway configuration) may contain sensitive information such as passwords, tokens, etc.
When the 'masking sensitive fields' feature is enabled, these fields get obfuscated, and their raw values are stored separately (in a Kubernetes secret). They are then populated internally when needed, during function deployment or api gateway creation.

> **Security note:** This feature is **disabled by default** in the official Helm chart (`platformConfig.sensitiveFields.maskSensitiveFields` is commented out, which resolves to `false`). When it is disabled, trigger credentials such as `password`, `secret`, and nested values like `attributes.sasl.password` are written verbatim into the `NuclioFunction` CRD and returned in plaintext by the Dashboard API (for example, `GET /api/functions`). Enable it for any deployment whose Dashboard or CRD store is reachable by clients that should not see those credentials — see [Securing the Dashboard](../setup/k8s/running-in-production-k8s.md#securing-the-dashboard) in the production guide for the full hardening checklist.

In api gateway config only `password` field is masked if 'masking sensitive fields' is enabled.
For function config there are some config fields that are [masked by default](https://github.com/nuclio/nuclio/blob/development/pkg/platformconfig/types.go#L303-L340). You can add custom sensitive fields to mask by specifying the regex to the path in the function configuration.
The masked fields are replaced with references (`$ref`) in the function configuration.
Example:
```yaml
  sensitiveFields:
    maskSensitiveFields: true
    customSensitiveFields:
    - "^/spec/triggers/.+/url$"
```

#### Writing a custom field path

The path a regex is matched against mirrors the JSON structure of the function configuration. Map keys are separated by
`/`, and **list items are addressed by a bracketed index**, not by a path separator. For example, the value of the first
environment variable is `/spec/env[0]/value` — a regex of `^/spec/env/.+$` matches nothing at all, and the field is
silently left unmasked. Matching is case insensitive.

#### Masking environment variables

Environment variables are not masked by default, but they can be, which keeps their values out of the `NuclioFunction`
CRD, out of the Dashboard API's responses, and out of the function's `Deployment` spec:

```yaml
  sensitiveFields:
    maskSensitiveFields: true
    customSensitiveFields:
    - '^/spec/env\[\d+\]/value$'
```

The function itself is unaffected: the processor restores the values from the mounted function secret on startup and
exports them to the process environment before the handler runs, so `os.environ['MY_ENV']` (Python), `process.env.MY_ENV`
(Node.js) and `os.Getenv("MY_ENV")` (Go) all return the real value.

Two caveats:

* Environment variables that take their value from elsewhere (`valueFrom` — config maps, secrets, field refs) are
  resolved by Kubernetes and are neither masked nor restored. Nuclio leaves them alone.
* References are keyed by list index, so the reference stored for `/spec/env[0]/value` follows position, not name. The
  reference and the secret are rewritten together on every deploy, so this is consistent — but a function whose
  environment is assembled from several sources (for example `functionAugmentedConfigs`) will have its indices shift as
  those sources change.

<a id="liveness-probe"></a>
### Liveness probe
Liveness probe is a configuration of [`v1.Probe`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.23/#probe-v1-core) type.<br/>
In general, a Probe describes a health check to be performed against a container to determine whether it is alive or ready to receive traffic.<br/>
In particular, the liveness probe is used to check if the function is alive and should be restarted if it is not.<br/>
For more information, [check out the Kubernetes docs](https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/).<br/>
Example:
```yaml
  livenessProbe:
    initialDelaySeconds: 30
    timeoutSeconds: 5
    periodSeconds: 10
    failureThreshold: 3
```

<a id="readiness-probe"></a>
### Readiness probe
Readiness probe is a configuration of [`v1.Probe`](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.23/#probe-v1-core) type.<br/>
In general, a Probe describes a health check to be performed against a container to determine whether it is alive or ready to receive traffic.<br/>
In particular, the readiness probe is used to check if the function is ready to receive traffic.<br/>
For more information, [check out the Kubernetes docs](https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/).<br/>
Example:
```yaml
  readinessProbe:
    initialDelaySeconds: 30
    timeoutSeconds: 5
    periodSeconds: 10
    failureThreshold: 3
```



<a id="default-function-pod-labels"></a>
### Default function pod labels (`kube.defaultFunctionPodLabels`)

Labels added to the pods of every function, such as labels that cluster add-ons select pods by:
```yaml
kube:
  defaultFunctionPodLabels:
    podLabelKey: podLabelValue
```

- The labels are added to the pod template of the function's deployment only. They aren't added to the deployment's
  selector or labels, nor to the function's service, HPA, ingress or cron trigger cron job pods.
- A label with the same key in the function's `metadata.labels`, or in a matching `functionAugmentedConfigs`
  deployment pod template, takes precedence.
- Keys and values must be valid Kubernetes labels, and keys can't use the reserved `nuclio.io/` prefix. An invalid
  value fails the platform's startup.
- The platform configuration is read on startup, so after changing it restart the controller. The controller then
  adds, changes or removes the labels on existing functions as it reconciles them, which rolls the pods of running
  functions once. A function that is scaled to zero gets the change when it scales up, and a function in an error
  state gets it once it's redeployed.
- The controller records the keys it added in the `nuclio.io/default-function-pod-labels` deployment annotation, and
  changes or removes only those. Labels set on the function, or by a `functionAugmentedConfigs` pod template, are
  never touched.

<a id="elastic-search"></a>
### Proxy logs from ElasticSearch or OpenSearch

To proxy logs from ElasticSearch or OpenSearch, you can use the `elasticsearch` configuration section. This allows you to specify the connection details and how logs should be retrieved.

Example:
```yaml
kube:
  elasticSearchConfig:
    url: {url}
    sslVerificationMode: none # either "none" or "full"
    username: {username}
    customQueryParameter: {any_custom_query_parameter} # optional
    index: {elastic-search-index} # index regexp
    projectNameField: {project-name-field} # optional, see below
```

`projectNameField` is optional and only needed as a defense-in-depth safety net: it names the
index field holding a function pod's `nuclio.io/project-name` label (e.g.
`kubernetes.labels.nuclio_io/project-name`, depending on how your log shipper indexes Kubernetes
labels). When set, log queries are additionally filtered on this field, so that logs can't leak
across projects even if two functions in different projects happen to share the same name. This
filter is skipped for legacy functions that have no project-name label at all, so it isn't an
unconditional guarantee for every function. When left unset (the default), no such filter is
applied. This is used by the dashboard's **Execution log** tab, on a function's page.

To add a password, you need to create a secret with a password for the ElasticSearch or OpenSearch instance:
```
kubectl create secret generic nuclio-es-secret --from-literal=password='password'
```
and set these parameters in helm values:
```yaml
  elasticSearchPassword:
    secretName: ""
    secretKey: ""
```

OR mount it to nuclio-dashboard deployment manually:
```sh
kubectl patch deployment nuclio-dashboard \
  -n <ns> \
  --type='json' \
  -p='[
    {
      "op": "add",
      "path": "/spec/template/spec/containers/0/env/-",
      "value": {
        "name": "NUCLIO_ELASTIC_SEARCH_PASSWORD",
        "valueFrom": {
          "secretKeyRef": {
            "name": "nuclio-es-secret",
            "key": "password"
          }
        }
      }
    }
  ]'
```

<a id="base-images"></a>
### Base Images (`baseImages`)

The `baseImages` configuration allows you to override the default base images used for building function processor images on a per-runtime basis.
This is useful when you need to use custom base images, such as in air-gapped environments or when using private registries.
If a runtime is not specified in the `baseImages` map, Nuclio will use the default base image for that runtime.

The configuration is a map where:
- **Key**: Runtime name (e.g., `golang`, `nodejs`); for Python, include both the name and version (e.g., `python:3.11`, `python:3.12`)
- **Value**: The base image to use for that runtime

Best practice example with explicit versions:
```yaml
runtimeBaseImages:
  nodejs: "custom-registry.io/node:20"
  python:3.11: "custom-registry.io/python:3.11"
  python:3.12: "custom-registry.io/python:3.12"
```

In this example:
- All Node.js functions will use `custom-registry.io/node:20` by default 
- All Golang functions will use the default Nuclio Go base image (`alpine:3.23`), since no image is explicitly specified
- Python 3.11 functions will specifically use `custom-registry.io/python:3.11`
- Python 3.12 functions will specifically use `custom-registry.io/python:3.12`
- Other python functions (without a version-specific match) will use `custom-registry.io/python:3.12`, since `3.12` is the current default Python version

> **Important - Python Version Compatibility:** Python base images are **not backward compatible** across versions. Each Python version requires its own wheel (.whl) files, and these wheels are not compatible across different Python versions.. Therefore, **avoid using a default Python base image** (i.e., `python` without a version). Always specify explicit Python versions (e.g., `python:3.12`, `python:3.11`).

## Project Secret-Based Service Account Enrichment and Validation

Nuclio now supports enriching and validating service accounts using project-specific Kubernetes secrets. This enables fine-grained control over which service accounts are allowed to run functions for a given project.

### Platform Configuration Options

Add the following fields to your Nuclio platform configuration:

```yaml
platform:
  kube:
    projectSecretTemplate: "{{ .ProjectName }}-nuclio-project-secret"
    projectSecretAllowedServiceAccountsKey: "allowedServiceAccounts"
    projectSecretForbiddenServiceAccountsKey: "forbiddenServiceAccounts"
    projectSecretDefaultServiceAccountKey: "defaultServiceAccount"
    defaultForbiddenServiceAccounts:
      - "cluster-admin"
      - "restricted-sa"
    defaultCronTriggerServiceAccount: "nuclio-cron"
```
| Field                                    | Description                                                                                                                         |
|------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------|
| `projectSecretTemplate`                  | A Go template used to compute the name of the Kubernetes secret that holds project-specific settings.                               |
| `projectSecretAllowedServiceAccountsKey` | The key in the secret that lists comma-separated allowed service accounts for the project.                                          |
| `projectSecretForbiddenServiceAccountsKey` | The key in the secret that lists comma-separated forbidden service accounts for the project.                                      |
| `projectSecretDefaultServiceAccountKey`  | The key in the secret containing the default service account for the project, used when no service account is explicitly specified. |
| `defaultForbiddenServiceAccounts`       | A list of forbidden service accounts enforced across the platform (merged with secret-based forbidden list).                         |
| `defaultCronTriggerServiceAccount`      | The service account of the CronJob pods of cron triggers, when function-level authentication is enabled and the function's HTTP trigger uses `api` or `browser` authentication; used by cron triggers that do not specify one. The Helm chart sets it to the cron service account it creates (`<fullName>-cron`, e.g. `nuclio-cron`) unless set. When function-level authentication is enabled it is validated when the platform configuration is loaded (a valid Kubernetes name, not in `defaultForbiddenServiceAccounts`); if unset, a warning is logged and deploying such a function fails. It is also validated against the project's secret-based lists when the CronJob is created. |

The `projectSecretTemplate` is rendered using the following context:
```go
templateData := map[string]interface{}{
    "ProjectName": projectName,
}
```
This allows to dynamically construct the secret name based on the project and namespace.

Data in a secret example:

```yaml
  defaultServiceAccount: "project-service-account"
  allowedServiceAccounts: "project-service-account,team-a-sa,team-b-sa"
  forbiddenServiceAccounts: "cluster-admin,restricted-sa"
```

### Enrichment and Validation logic overview
The function's service account (SA) is enriched or validated based on the presence of a project-level secret and whether a SA is explicitly provided in the function spec. The logic works as follows:

#### ✅ Scenario 1: Function SA is provided & project secret exists
- Validate that the provided SA is included in the list defined under the `allowedServiceAccounts` key in the secret.
- Validate that the provided SA is **not** included in the merged forbidden list (platform + secret).
- ❌ If the SA is **not** in the allowed list, the function deployment **fails**.
- ❌ If the SA is **in** the forbidden list, the function deployment **fails**, even if it is allowed.

#### ✅ Scenario 2: Function SA is provided & project secret does **not** exist
- Use the function's provided SA **as-is**, with no validation or enrichment.

#### ✅ Scenario 3: Function SA is **not** provided & project secret exists
- Use the value from the secret's `defaultServiceAccount` key as the service account.

#### ✅ Scenario 4: Function SA is **not** provided & project secret does **not** exist
- Use the platform's default service account from the platform configuration (this is controlled by a separate feature).
