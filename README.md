# Doppler Kubernetes Operator

Automatically sync secrets from Doppler to Kubernetes and auto-reload deployments when secrets change.

![Doppler Kubernetes Operator Diagram](docs/diagram.jpg)

## Overview

- The Doppler Kubernetes Operator is a controller which runs inside a deployment on your Kubernetes cluster
- It manages custom resources called `DopplerSecret`s, each of which contains a reference to a Kubernetes secret containing your Doppler Service Token and a reference to the Kubernetes secret where Doppler secrets should be synced
- The operator continuously monitors the Doppler API for changes to your Doppler config and updates the managed Kubernetes secret automatically
- If the secrets have changed, the operator can also reload deployments using the Kubernetes secret. See below for details on configuring auto-reload.

## Step 0: Enable Kubernetes Secret Encryption at Rest

The Doppler Kubernetes Operator uses [Kubernetes Secrets](https://kubernetes.io/docs/concepts/configuration/secret/) to store sensitive data.

Kubernetes Secrets are, by default, stored as unencrypted base64-encoded strings. By default they can be retrieved - as plain text - by anyone with API access, or anyone with access to Kubernetes' underlying data store, etcd. Therefore, Kubernetes recommends enabling [encryption at rest](https://kubernetes.io/docs/tasks/administer-cluster/encrypt-data/) to secure this data.

## Step 1: Deploy the Operator

### Using Helm

You can install the latest Helm chart with:

```bash
helm repo add doppler https://helm.doppler.com
helm install --generate-name doppler/doppler-kubernetes-operator
```

Updates can be performed with `helm upgrade`.

One caveat is that [Helm cannot update custom resource definitions (CRDs)](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/#some-caveats-and-explanations).
To simplify this, Doppler guarantees that CRDs will remain backwards compatible. CRDs can be updated directly from the Helm chart manifest with:

```bash
helm repo update
helm pull doppler/doppler-kubernetes-operator --untar
kubectl apply -f doppler-kubernetes-operator/crds/all.yaml
```

### Using `kubectl`

You can also deploy the operator by applying the latest installation YAML directly:

```bash
kubectl apply -f https://github.com/DopplerHQ/kubernetes-operator/releases/latest/download/recommended.yaml
```

Regardless of the installation method, this will use your locally-configured `kubectl` to:

- Create a `doppler-operator-system` namespace
- Create the resource definition for a `DopplerSecret`
- Setup a service account and RBAC role for the operator
- Create a deployment for the operator inside of the cluster

You can verify that the operator is running successfully in your cluster with `./tools/operator-logs.sh`. This waits for the deployment to roll out and then tails the log. You can leave this command running to keep monitoring the logs or quit safely with Ctrl-C.

## Step 2: Create a `DopplerSecret`

A `DopplerSecret` is a custom Kubernetes resource with references to two secrets:

- A Kubernetes secret containing either your Doppler Service Token (in the `serviceToken` field) OR OIDC configuration (in the `identity` field) for authentication (AKA "Doppler Token Secret")
- A Kubernetes secret where your synced Doppler secrets will be stored (AKA "Managed Secret"). This secret will be created by the operator if it does not already exist. If it does exist, the operator takes it over: on every sync it replaces the secret's data with your Doppler secrets, removing any keys you added yourself. Keep values that don't come from Doppler in a separate secret.

> Note: While these resources can be created in any namespace, it is recommended that you create your Doppler Token Secret and DopplerSecret inside the `doppler-operator-system` namespace to prevent unauthorized access. The managed secret should be namespaced with the deployments which will use the secret.

### Authentication Setup

The operator supports two authentication methods: Service Token and OIDC.

Configure either a Workplace Role or a set of Project Access permissions on your Doppler Service Account to allow the appropriate access.

#### Option 1: Service Token Authentication

Generate a Doppler Service Token and create a secret:

```bash
kubectl create secret generic doppler-token-secret -n doppler-operator-system --from-literal=serviceToken=dp.st.dev.XXXX
kubectl label secret doppler-token-secret -n doppler-operator-system secrets.doppler.com/subtype=dopplerToken
```

If you have the Doppler CLI installed, you can generate a Doppler Service Token from the CLI and create the Doppler token secret in one step:

```bash
kubectl create secret generic doppler-token-secret -n doppler-operator-system --from-literal=serviceToken=$(doppler configs tokens create doppler-kubernetes-operator --project example-project --config prd --plain)
kubectl label secret doppler-token-secret -n doppler-operator-system secrets.doppler.com/subtype=dopplerToken
```

The `secrets.doppler.com/subtype=dopplerToken` label is optional. It lets the operator cache
this secret instead of reading it from the Kubernetes API on every sync. See
[Token Secret Caching](#token-secret-caching).

#### Option 2: OIDC Authentication

First, ensure your cluster's OIDC discovery URLs are publicly accessible. Then create a Doppler [Service Account Identity](https://docs.doppler.com/docs/service-account-identities) with:

- **Audience**:
  - If using identity in tokenSecret: `dopplerTokenSecret:doppler-operator-system:doppler-token-secret`, where `doppler-token-secret` is the name of the tokenSecret and `doppler-operator-system` is the namespace.
  - If using identity in DopplerSecret spec: `dopplerSecret:doppler-operator-system:dopplersecret-test`, where `dopplersecret-test` is the name of the DopplerSecret and `doppler-operator-system` is the namespace.
- **Subject**: `system:serviceaccount:doppler-operator-system:doppler-operator-controller-manager`, the operator's shared ServiceAccount.

Either create a secret containing your identity:

```bash
kubectl create secret generic doppler-token-secret -n doppler-operator-system --from-literal=identity=YOUR_IDENTITY_ID
kubectl label secret doppler-token-secret -n doppler-operator-system secrets.doppler.com/subtype=dopplerToken
```

Or include the identity directly in the DopplerSecret spec (see Service Account Identity example below).

### Creating the DopplerSecret

Next, create a `DopplerSecret` that references your authentication secret and defines the location of the managed secret:

**Example with Doppler token secret:**

```yaml
apiVersion: secrets.doppler.com/v1alpha1
kind: DopplerSecret
metadata:
  name: dopplersecret-test # DopplerSecret Name
  namespace: doppler-operator-system
spec:
  tokenSecret: # References the auth secret created above (containing Service Token or Service Account Identity)
    name: doppler-token-secret
  project: example-project # Doppler project
  config: prd # Doppler config
  managedSecret: # Kubernetes managed secret (will be created if does not exist)
    name: doppler-test-secret
    namespace: default # Should match the namespace of deployments that will use the secret
```

**Example with Service Account Identity provided in DopplerSecret spec:**

```yaml
apiVersion: secrets.doppler.com/v1alpha1
kind: DopplerSecret
metadata:
  name: dopplersecret-test
  namespace: doppler-operator-system
spec:
  identity: 00000000-0000-0000-0000-000000000000 # Doppler Service Account Identity
  project: example-project
  config: prd
  managedSecret:
    name: doppler-test-secret
    namespace: default
```

If you're following along with these example names, you can apply this sample directly:

```bash
kubectl apply -f config/samples/secrets_v1alpha1_dopplersecret.yaml
```

### Verify Secret Creation

Check that the associated Kubernetes secret has been created:

```bash
# List all Kubernetes secrets created by the Doppler operator
kubectl describe secrets --selector=secrets.doppler.com/subtype=dopplerSecret
```

The operator continuously watches for secret updates from Doppler and when detected, automatically and instantly updates the associated secret.

Next, we'll cover how to configure a deployment to use the Kubernetes secret and enable auto-reloading for Deployments.

## Step 3: Configuring a Deployment

### Using the Secret in a Deployment

To use the secret created by the operator, we can use the managed secret in one of three ways. These methods are also covered in greater detail in the [Kubernetes Secrets documentation](https://kubernetes.io/docs/concepts/configuration/secret/).

#### `envFrom`

The `envFrom` field will populate a container's environment variables using the secret's Key-Value pairs:

```yaml
envFrom:
  - secretRef:
      name: doppler-test-secret # Kubernetes secret name
```

#### `valueFrom`

The `valueFrom` field will inject a specific environment variable from the Kubernetes secret:

```yaml
env:
  - name: MY_APP_SECRET # The name of the environment variable exposed in the container
    valueFrom:
      secretKeyRef:
        name: doppler-test-secret # Kubernetes secret name
        key: MY_APP_SECRET # The name of the key in the Kubernetes secret
```

#### `volume`

The `volume` field will create a volume that is populated with files containing the Kubernetes secret:

```yaml
volumes:
  - name: secret-volume
    secret:
      secretName: doppler-test-secret # Kubernetes secret name
```

Your deployment can use this volume by mounting it to the container's filesystem:

```yaml
volumeMounts:
  - name: secret-volume
    mountPath: /etc/secrets
    readOnly: true
```

### Automatic Redeployments

In order for the operator to reload a deployment, three things must be true:

- The deployment is in the same namespace as the managed secret
- The deployment has the `secrets.doppler.com/reload` annotation set to `'true'` (string)
- The deployment uses the managed secret

Here's an example of the reload annotation:

```yaml
annotations:
  secrets.doppler.com/reload: 'true'
```

The Doppler Kubernetes operator reloads deployments by updating an annotation with the name `secrets.doppler.com/secretsupdate.<KUBERNETES_SECRET_NAME>`. When this update is made, Kubernetes will automatically redeploy your pods according to the [deployment's configured strategy](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#strategy).

Rolling the operator back to a version from before the [change check](#reconciling-many-dopplersecrets) reloads a deployment once if its managed secret carries a version this operator generated, which the older operator does not recognise. The operator generates the version when it writes a secret on a Doppler server that supports the check. A secret it last wrote while the server did not support the check, or while the check was failing, carries the Doppler API's own version and does not reload.

### Full Examples

Complete examples of these different deployment configurations can be found below:

- [`deployment-envfrom.yaml`](config/samples/deployment-envfrom.yaml)
- [`deployment-valuefrom.yaml`](config/samples/deployment-valuefrom.yaml)
- [`deployment-volume.yaml`](config/samples/deployment-volume.yaml)

If you've named your managed Kubernetes secret `doppler-test-secret` in the previous step, you can apply any of these examples directly:

```bash
kubectl apply -f config/samples/deployment-envfrom.yaml
kubectl rollout status -w deployment/doppler-test-deployment-envfrom
```

Once the Deployment has completed, you can view the logs of the test container:

```bash
kubectl logs -lapp=doppler-test --tail=-1
```

Setup is complete! To test the sync behavior, modify a secret in the Doppler dashboard and wait 60 seconds. Run the logs command again (or use the `watch` command) to see the pods automatically restart with the new secret data.

## Name Transformers

Name Transformers enable secret names to transformed from Doppler's `UPPER_SNAKE_CASE` format into any of the following environment variable compatible formats:

| Type        | Default           | Transform        |
| ----------- | ----------------- | ---------------- |
| camel       | API_KEY           | apiKey           |
| upper-camel | API_KEY           | ApiKey           |
| lower-snake | API_KEY           | api_key          |
| tf-var      | API_KEY           | TF_VAR_api_key   |
| dotnet-env  | SMTP\_\_USER_NAME | Smtp\_\_UserName |
| lower-kebab | API_KEY           | api-key          |

Simply add the `nameTransformer` field with any of the above types:

```yaml
apiVersion: secrets.doppler.com/v1alpha1
kind: DopplerSecret
metadata:
  name: dopplersecret-test
  namespace: doppler-operator-system
spec:
  tokenSecret:
    name: doppler-token-secret
  managedSecret:
    name: doppler-test-secret
    namespace: default
  nameTransformer: dotnet-env
```

The `nameTransformer` values are also validated prior to admission to prevent transformation failures.

## Download Formats

Instead of the standard Key / Value pairs, you can download secrets as a single file in the following formats:

- json
- dotnet-json
- env
- env-no-quotes
- yaml

When `format` is specified, a single `DOPPLER_SECRETS_FILE` key is set in the created secret with the string contents of the downloaded file.

Simply add the `format` field:

```yaml
apiVersion: secrets.doppler.com/v1alpha1
kind: DopplerSecret
metadata:
  name: dotnet-webapp-appsettings
  namespace: doppler-operator-system
spec:
  tokenSecret:
    name: doppler-token-dotnet-webapp
    namespace: doppler-operator-system
  managedSecret:
    name: dotnet-webapp-appsettings
    namespace: default
  format: dotnet-json
```

You can then configure your deployment spec to mount the file at the desired path:

```yaml
...
    spec:
      containers:
        - name: dotnet-webapp
          volumeMounts:
            - name: doppler
              mountPath: /usr/src/app/secrets 
              readOnly: true
      volumes:
        - name: doppler
          secret:
            secretName: dotnet-webapp-appsettings  # Managed secret name
            optional: false
            items:
              - key: DOPPLER_SECRETS_FILE # Hard-coded by Operator when format specified
                path: appsettings.json # Name or path to file name appended to container mountPath
```

## Specifying Secret Subsets to Sync

You can have the operator only sync a subset of secrets in a Doppler config. To do this, specify them in the `secrets` spec property:

```yaml
apiVersion: secrets.doppler.com/v1alpha1
kind: DopplerSecret
metadata:
  name: dopplersecret-test
  namespace: doppler-operator-system
spec:
  tokenSecret:
    name: doppler-token-secret
  secrets:
    - HOSTNAME
    - PORT
  managedSecret:
    name: doppler-test-secret
    namespace: default
```

If this property is omitted all secrets are synced.

## Specifying Labels and Annotations on a Managed Secret

You can specify labels and annotations that the operator should add to the managed Kubernetes `Secret` resource. To do this, specify them in the `managedSecret.labels` and `managedSecret.annotations` spec properties.

```yaml
apiVersion: secrets.doppler.com/v1alpha1
kind: DopplerSecret
metadata:
  name: dopplersecret-test
  namespace: doppler-operator-system
spec:
  tokenSecret:
    name: doppler-token-secret
  managedSecret:
    name: doppler-test-secret
    namespace: default
    labels:
      doppler-secret-label: test
    annotations:
      doppler-secret-annotation: test
```

## Kubernetes Secret Types and Value Encoding

By default, the operator syncs secret values as they are in Doppler to an [`Opaque` Kubernetes secret](https://kubernetes.io/docs/concepts/configuration/secret/) as Key / Value pairs.

In some cases, the secret name or value stored in Doppler is not the format required for your Kubernetes deployment.
For example, you might have Base64-encoded TLS data that you want to copy to a native Kubernetes TLS secret (`kubernetes.io/tls`).

You can use [custom types and processors](docs/custom_types_and_processors.md) to achieve this.

## Token Secret Caching

The operator holds only the Kubernetes Secrets it needs in memory: the managed secrets it
writes, and any token secrets you have opted in. It doesn't list or watch any other Secret,
so its memory doesn't grow with the number of Secrets in the cluster.

Managed secrets are opted in automatically: the operator labels them
`secrets.doppler.com/subtype=dopplerSecret` when it creates them. Token secrets are yours, so
the operator doesn't modify them. To opt one in, add the label yourself:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: doppler-token-secret
  namespace: doppler-operator-system
  labels:
    secrets.doppler.com/subtype: dopplerToken
type: Opaque
stringData:
  serviceToken: dp.st.dev.XXXX
```

Or on a secret that already exists:

```bash
kubectl label secret doppler-token-secret -n doppler-operator-system secrets.doppler.com/subtype=dopplerToken
```

The label is optional. Without it, the operator reads the token secret from the Kubernetes
API once per sync per `DopplerSecret`. That's one extra API call, which only matters if you
run many hundreds of `DopplerSecret` resources. Nothing else changes. The operator logs a
one-line reminder the first time it reads an unlabelled token secret.

The operator doesn't apply this label for you, because writing to a Secret it doesn't own
would conflict with whatever does own it: Terraform and Argo CD would report the label as
configuration drift, and Flux would revert it on the next reconcile.

To turn off Secret caching entirely, start the operator with `--enable-secret-cache=false`.
It then reads every Secret from the API server and caches none, which uses slightly less
memory in exchange for more API calls.

## Reconciling Many DopplerSecrets

The operator resyncs each `DopplerSecret` every `resyncSeconds` (60 by default). Most resyncs make one request to the Doppler API, a check for changes that carries no credentials, and the operator downloads the secrets with an authenticated request when that check reports a change. Because the check carries no credentials, a revoked or expired token keeps `SecretSyncReady` at `True` until the secrets change or the check expires, which is at most 24 hours after the last download. If the Doppler server does not support the check, each resync makes one authenticated request instead, and the operator looks for support again about once an hour. While the check is degraded, the Doppler server can ask the operator to keep the secrets it has and check again later, rather than download them. The operator then leaves the managed secret as it is and downloads the secrets about once every 15 minutes until the check recovers. By default it reconciles one `DopplerSecret` at a time.

If you have hundreds of `DopplerSecret` resources and resyncs fall behind, start the operator with `--max-concurrent-reconciles` to reconcile several at once. [Setting Operator Flags](#setting-operator-flags) explains how.

More concurrent reconciles send requests to the Doppler API faster, which counts against your Doppler API rate limits. Raising `resyncSeconds` on `DopplerSecret` resources that rarely change reduces the load instead.

Each reconcile also writes to the Kubernetes API. The operator limits its requests for each kind of Kubernetes resource, such as `DopplerSecret`, `Secret` or `Deployment`, to 20 per second, with bursts of up to 30. If you raise `--max-concurrent-reconciles`, raise `--kube-api-qps` and `--kube-api-burst` with it, or the extra reconciles wait on that limit. Both flags must be greater than 0.

If two `DopplerSecret` resources reload the same deployment, concurrent reconciles can conflict when writing to it. The conflict sets the `DeploymentReloadReady` condition to `False` until the next sync, when the operator retries the write.

### Setting Operator Flags

`--max-concurrent-reconciles`, `--kube-api-qps` and `--kube-api-burst` need operator version 1.8.0 or later. Older versions don't recognize them, and the `manager` container fails to start with `flag provided but not defined`.

Flags go in the `args` of the `manager` container in the `doppler-operator-controller-manager` Deployment. Neither the Helm chart nor `recommended.yaml` has a setting for them yet, so you add them to that list with a patch.

#### With `recommended.yaml`

Deploy `recommended.yaml` through a kustomization that patches the `manager` container. For example, save this as `kustomization.yaml` in a directory of its own:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - https://github.com/DopplerHQ/kubernetes-operator/releases/latest/download/recommended.yaml
patches:
  - patch: |-
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: doppler-operator-controller-manager
        namespace: doppler-operator-system
      spec:
        template:
          spec:
            containers:
              - name: manager
                args:
                  - --health-probe-bind-address=:8081
                  - --metrics-bind-address=127.0.0.1:8080
                  - --leader-elect
                  - --max-concurrent-reconciles=4
                  - --kube-api-qps=50
                  - --kube-api-burst=100
```

The `args` list replaces the container's existing arguments, so keep the first three. Use `kubectl apply -k <directory>` instead of `kubectl apply -f` to deploy and to update.

#### With Helm

The Helm chart has no setting for operator flags yet. To keep flags across `helm install`, `helm upgrade` and `helm rollback`, apply the same patch to the chart's output with a [post-renderer](https://helm.sh/docs/topics/advanced/#post-rendering).

To try a flag quickly, you can edit the Deployment directly with `kubectl patch` or `kubectl edit`. Your next `helm upgrade` or `helm rollback` either reverts the change or fails with a field conflict on the `manager` container's `args`.

## Failure Strategy and Troubleshooting

### Inspecting Status

If the operator fails to fetch secrets from the Doppler API (e.g. a connection problem or invalid service token), no changes are made to the managed Kubernetes secret or your deployments. The operator will continue to attempt to reconnect to the Doppler API indefinitely.

The `DopplerSecret` uses `status.conditions` to report its current state and any errors that may have occurred.

In this example, our Doppler service token has been revoked and the operator is reporting an error condition:

```
$ kubectl describe dopplersecrets -n doppler-operator-system
Name:         dopplersecret-test
Namespace:    doppler-operator-system
Labels:       <none>
Annotations:  <none>
API Version:  secrets.doppler.com/v1alpha1
Kind:         DopplerSecret
Metadata:
  ...
Spec:
  ...
Status:
  Conditions:
    Last Transition Time:  2021-06-02T15:46:57Z
    Message:               Secret update failed: Doppler Error: Invalid Service token
    Reason:                Error
    Status:                False
    Type:                  secrets.doppler.com/SecretSyncReady
    Last Transition Time:  2021-06-02T15:46:57Z
    Message:               Deployment reload has been stopped due to secrets sync failure
    Reason:                Stopped
    Status:                False
    Type:                  secrets.doppler.com/DeploymentReloadReady
Events:                    <none>
```

You can safely modify your token Kubernetes secret or `DopplerSecret` at any time. To update our Doppler service token, we can modify our token Kubernetes secret directly and the changes will take effect immediately.

The `DopplerSecret` resource manages the managed Kubernetes secret but does not officially own it. Therefore, deleting a `DopplerSecret` will not automatically delete the managed secret.

### Included Tools

- [`tools/get-secret.sh`](tools/get-secret.sh) - fetch and decode a Kubernetes secret
- [`tools/operator-logs.sh`](tools/operator-logs.sh) - wait for the operator deployment to roll out, then tail the logs

## Uninstalling

To uninstall the operator, first delete any `DopplerSecret` resources and any referenced Kubernetes secrets that are no longer needed.

```bash
kubectl delete dopplersecrets --all --all-namespaces
kubectl delete secret doppler-token-secret -n doppler-operator-system
```

If you installed the operator with Helm, you can use `helm uninstall` to remove the installation resources. Otherwise, run the following command:

```bash
kubectl delete -f https://github.com/DopplerHQ/kubernetes-operator/releases/latest/download/recommended.yaml
```

## Development

This project uses the [Operator SDK](https://sdk.operatorframework.io).

When developing locally, you can run the operator using:

```bash
make install run
```

See the [Operator SDK Go Tutorial](https://sdk.operatorframework.io/docs/building-operators/golang/tutorial/#run-the-operator) for more information.

## Release

This project is released with Github Actions. Adding a Github Release will start an action which builds the operator image and publishes it to DockerHub. Tag names should match the pattern `vX.X.X`.
