# Deployment-neutral module TCK

`framework/testing/module` provides the shared live-cluster technology
compatibility kit for OpenDataHub platform modules. It does not install a
module, render Helm/Kustomize sources, or depend on `odh-platform-tools`.
Callers deploy the module by any mechanism, describe the resulting resources
with `module.Spec`, and run the TCK with standard Kubernetes clients.

## What it verifies

The TCK runs these cases in order:

1. `deployment-fidelity`
   - the controller Deployment exists and is fully rolled out, and the platform
     ConfigMap exists;
   - optional owner references match the caller's expectation;
   - platform environment variables are present;
   - controller/init images and nonempty related-image values match the
     supplied deployment expectations exactly; empty related-image values are
     optional and are not checked for presence;
   - the platform ConfigMap contains the expected semantic version.
2. `baseline`
   - the module API is discoverable, cluster-scoped, and has a status endpoint;
   - the module instance is present;
   - `Ready=True` and `ProvisioningSucceeded=True`;
   - `status.phase` and `status.observedGeneration` are current;
   - the module's `platform` release matches the platform version.
3. Optional probes:
   - `controller-restart` deletes one controller Pod and waits for a new ready
     Pod;
   - `platform-version` changes the authoritative platform version, waits for
     the module to consume the new version, restores the original value, and
     waits again. By default it updates the platform ConfigMap directly; callers
     whose orchestrator owns that ConfigMap should provide
     `RunOptions.PlatformVersionUpdater` instead. It never restarts the module
     controller itself;
   - `instance-recreate` deletes and recreates only a test-owned instance.

Failure diagnostics are focused on the module, Deployment, Pods, ConfigMap,
and Events. Object snapshots redact sensitive fields, annotations, ConfigMap
data, and literal container environment values. Raw controller logs are
intentionally omitted. Secrets are never listed or read.

## Example

```go
clients := module.Clients{
    Discovery: discoveryClient,
    Dynamic:   dynamicClient,
    Kube:      kubeClient,
}

service := module.NewServiceFromClients(clients)

result, err := service.Run(ctx, module.Spec{
    GVK:  moduleGVK,
    Name: "default-example",
    Namespace: "opendatahub",
    Deployment: module.DeploymentSpec{
        Name:          "example-controller",
        ContainerName: "manager",
    },
    ConfigMap: module.ConfigMapSpec{
        Name:               "odh-example-config",
        PlatformVersionKey: "platformVersion",
    },
    Platform: module.PlatformExpectations{
        Phase:                 module.PhaseReady,
        Version:               "3.0.0",
        ApplicationsNamespace: "opendatahub",
        Type:                  "OpenDataHub",
    },
    Images: module.ImageExpectations{
        Controller: "quay.io/example/controller:v1",
        Related: map[string]string{
            "RELATED_IMAGE_OPERAND": "quay.io/example/operand:v1",
        },
    },
}, module.RunOptions{
    Timeout:                     5 * time.Minute,
    AllowExistingInstanceProbes: true,
    ProbePlatformVersion:        "3.0.1",
    Probes: []module.Probe{
        module.ProbeControllerRestart,
        module.ProbePlatformVersion,
    },
})
if err != nil || !result.Passed() {
    // Publish result.Cases and diagnostics from the selected directory.
}
```

For test-owned mode, set `Spec.Fixture` to one cluster-scoped instance object.
The TCK validates its GVK and name, refuses an existing object, marks the
created object with a unique run identity, and deletes it with a UID
precondition during bounded cleanup.

When an orchestrator owns the platform ConfigMap, provide
`RunOptions.PlatformVersionUpdater` to change the orchestrator's authoritative
version instead of allowing the TCK to mutate the ConfigMap directly. The
platform-version key must already exist when using an updater. The callback is
invoked once with the probe version and once with the original version; each
invocation should wait until the new version is observable by the module. The
callback owns synchronization with the authoritative source and must avoid
overwriting a newer concurrent version.

## `odh-platform-tools` integration

`odh-platform-tools module test` remains the CLI entry point. It loads and
defaults `PlatformModuleDefinition`, resolves tools-specific image tokens and
related-image sources, converts them to `module.Spec`, and delegates live
checks to this package. Its CLI reports and exit codes remain tools concerns.

This separation permits the same TCK to be used after deployment by the ODH
operator or by a module repository's own pipeline. Those callers provide their
own owner expectation or omit ownership checking when deployment ownership is
established outside Kubernetes owner references.

## Module versioning

`framework/testing` is a nested Go module. Consumers must depend on that
module explicitly; importing `framework` does not make the testing module
available. During local multi-repository development, the nested module uses a
local replacement for the sibling framework module. Publish and consume a
coordinated utilities testing-module version before using the TCK from a
standalone tools or module-repository checkout.
