# AWS Quickstart

Connect one AWS account to Versus with the access key of a new read-only IAM
user, and see its resources, issues, changes and cost. Pick one way to run
Versus:

- Option A: Docker Compose on a laptop.
- Option B: `helm install` in a Kubernetes cluster, with the key in a
  Kubernetes Secret.

Both give the same result: the Versus UI with the account already connected.

> **Note:** For production, use a read-only IAM role instead of a long-lived key.
> See [AWS with an IAM role](/examples/aws-connect-role).

## Before you start

You need:

- The AWS CLI v2, signed in as someone who may create IAM users in the
  account you connect.
- For Option A: Docker with Docker Compose v2.
- For Option B: a Kubernetes cluster with `kubectl` pointed at it, and Helm
  3.8 or newer.
- For cost on the FinOps page: Cost Explorer turned on in the account. Open
  the [Billing and Cost Management console](https://console.aws.amazon.com/costmanagement/home),
  then Cost Explorer, and turn it on once. AWS can take up to 24 hours to
  fill in cost data after that.

What Versus can read:

| | |
| --- | --- |
| Access | Read-only: names, settings, statuses, links and counts of your resources, CloudTrail change history, and cost. |
| Data | Not read. Object contents, secret values, parameters, table items, function code and log lines are denied. |
| Tag values | Kept only for tag keys on the allowlist. Others show as `[redacted]`. |
| Changes | None. Versus never creates, edits or deletes anything in your account. |

### Create the IAM user and its key

1. Clone the repository. It holds the policy, the Compose files and the
   chart:

   ```bash
   git clone -b dev https://github.com/VersusControl/versus-incident.git
   cd versus-incident
   ```

2. Create the user and attach the read-only quickstart policy
   ([`scripts/aws/versus-quickstart-policy.json`](https://github.com/VersusControl/versus-incident/blob/dev/scripts/aws/versus-quickstart-policy.json)):

   ```bash
   aws iam create-user --user-name versus-quickstart
   aws iam put-user-policy --user-name versus-quickstart --policy-name versus-quickstart --policy-document file://scripts/aws/versus-quickstart-policy.json
   ```

3. Create an access key.

   ```bash
   aws iam create-access-key --user-name versus-quickstart
   ```

   The command prints `AccessKeyId` and `SecretAccessKey`. AWS shows the secret
   only once.

4. Load the key, the region and the account ID. `read` asks for each
   value, so the key never lands in your shell history. Paste the values from
   step 3 when asked:

   ```bash
   unset AWS_SESSION_TOKEN
   printf "Access key ID: "; read -r AWS_ACCESS_KEY_ID; export AWS_ACCESS_KEY_ID
   printf "Secret access key: "; read -rs AWS_SECRET_ACCESS_KEY; echo; export AWS_SECRET_ACCESS_KEY
   export AWS_REGION=us-east-1
   export AWS_ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
   ```

   The key lives only in this terminal. Close it when you are done, and don't
   save the key in a file.

   If the last command fails with `InvalidClientTokenId`, wait ten seconds for
   the new key to take effect and run it again.

5. Pick the Versus image that has the AWS pages:

   ```bash
   export VERSUS_IMAGE=ghcr.io/versuscontrol/versus-incident:latest
   ```

## Option A: Docker Compose

1. Start Versus from the repository folder:

   ```bash
   cd examples/quickstart/aws && docker compose up -d
   ```

   If a variable is missing, Compose stops and names it.

2. Open the UI. Browse to `http://localhost:3000` and sign in with the
   gateway secret `change-me`. To use your own, export
   `GATEWAY_SECRET=$(openssl rand -hex 32)` before step 1.

   The account is already listed in AWS > Settings as Quickstart, marked
   From config.

   Go to [What you'll see](#what-youll-see).

## Option B: Helm

Run these from the repository folder, in the same terminal as the exports.

1. Create the namespace and the two Secrets: one for sign-in, one for
   the access key.

   ```bash
   kubectl create namespace versus
   kubectl -n versus create secret generic versus-incident --from-literal=gateway_secret=$(openssl rand -hex 32)
   kubectl -n versus create secret generic versus-aws --from-literal=AWS_ACCESS_KEY_ID="$AWS_ACCESS_KEY_ID" --from-literal=AWS_SECRET_ACCESS_KEY="$AWS_SECRET_ACCESS_KEY"
   ```

2. Write the values file. It fills in the image, account and region
   you exported:

   ```bash
   cat > versus-aws-values.yaml <<EOF
   gatewaySecretExistingSecret: versus-incident
   image:
     tag: "${VERSUS_IMAGE##*:}"
   connectors:
     aws:
       enable: true
       accounts:
         - accountId: "${AWS_ACCOUNT_ID}"
           displayName: Quickstart
           regions: [${AWS_REGION}]
       credentials:
         existingSecret: versus-aws
       optionalData:
         costExplorer: true
   EOF
   ```

   The chart passes the key to Versus as environment variables, never
   through the ConfigMap. `costExplorer: true` turns on cost for the FinOps
   page; leave it out to skip the paid Cost Explorer reads.

3. Install the chart.

   ```bash
   helm install versus-incident ./helm/versus-incident --namespace versus -f versus-aws-values.yaml
   ```

4. Wait until it is ready.

   ```bash
   kubectl -n versus rollout status deploy/versus-incident
   ```

5. Open the UI. This command keeps running. Leave it, and open a second
   terminal for the next step:

   ```bash
   kubectl -n versus port-forward svc/versus-incident 3000:3000
   ```

   Then browse to `http://localhost:3000`.

6. Sign in. Print the sign-in secret, then paste it into
   **Gateway secret**:

   ```bash
   kubectl -n versus get secret versus-incident -o jsonpath='{.data.gateway_secret}' | base64 -d; echo
   ```

   The account is listed in AWS > Settings as Quickstart, marked
   From config.

## What you'll see

The first time, Versus reads the whole account. In AWS > Settings the
account shows First sync, with a count such as `6 of 26 ready`, and each
service moves from Waiting to Loading to Ready.

![The account during its first sync in AWS Settings, with services filling in one by one](../../docs/images/aws-quickstart-preparing-dark.png)

*The first sync in progress: services fill in as Versus reads them.*

Then open AWS > Overview.

![AWS Overview: the summary card, Needs attention with the top issues, Resources by type, the Accounts table and Changes by people](../../docs/images/aws-overview-dark.png)

*The Overview: what needs attention, your accounts, and what people changed.*

## Check it works

- AWS > Settings shows the account as Connected, with a count such as
  `22 of 24 readable`.
- AWS > Overview shows Accounts `1/1` and a Resources count.
- AWS > Resources lists the account's resources.
- AWS > Changes lists changes from the last 24 hours.
- AWS > FinOps shows your spend, or Waiting for the first complete day
  of cost data on a new account.

## Next steps

| Goal | How |
| --- | --- |
| Run in production without a long-lived key | [AWS with an IAM role](/examples/aws-connect-role) |
| Run on EKS with several accounts | [AWS on EKS](/examples/aws-eks-irsa-pod-identity) |
| Learn each AWS page | [AWS Connector](/agent/connectors/aws) |
| Set regions, tags and cost in a config file | [AWS Configuration](/agent/aws/configuration) |
| Tune cost reads and budgets | [FinOps setup](/agent/aws/configuration#finops-setup) |

## Troubleshooting

| What you see | Fix |
| --- | --- |
| The Versus server has no AWS identity | The key did not reach Versus. Option A: export it, then `docker compose up -d`. Option B: check the `versus-aws` Secret exists, then `kubectl -n versus rollout restart deploy/versus-incident`. |
| The AWS credentials belong to another account | Run the `export AWS_ACCOUNT_ID=...` command again with the same key. Option A: `docker compose up -d`. Option B: write the values file again, then `helm upgrade versus-incident ./helm/versus-incident -n versus -f versus-aws-values.yaml`. |
| The server's AWS credentials are not valid, on the FinOps page | The key was deleted or made inactive. Create a new one and export it. Option A: `docker compose up -d`. Option B: create the `versus-aws` Secret again, then restart the deployment. |
| A service shows Denied | Add the permission the panel names to the `versus-quickstart` policy, then click **Recheck** on the account. |
| Not on this support plan | Expected. The service needs a higher AWS Support plan. It does not count as denied. |
| Sign-in says Credential rejected by the agent. (Option B) | Print the secret again with the command from step 6, and paste the whole value. |
| The pod does not start (Option B) | Run `kubectl -n versus get pods`, then `kubectl -n versus logs deploy/versus-incident`. |

## Rotate the key

Rotate the quickstart key at least every 90 days, and right away if it may
have leaked. Sign in as yourself, not with the quickstart key, then create a
new key, give it to Versus, and delete the old one:

```bash
OLD_KEY_ID="$AWS_ACCESS_KEY_ID"
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
aws iam create-access-key --user-name versus-quickstart
```

Load the new key with step 4 of [Before you start](#before-you-start), then:

- Option A: `docker compose up -d` from `examples/quickstart/aws`.
- Option B: replace the Secret and restart Versus:

  ```bash
  kubectl -n versus create secret generic versus-aws --from-literal=AWS_ACCESS_KEY_ID="$AWS_ACCESS_KEY_ID" --from-literal=AWS_SECRET_ACCESS_KEY="$AWS_SECRET_ACCESS_KEY" --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n versus rollout restart deploy/versus-incident
  ```

When AWS > Settings shows the account as connected again, delete the old
key (sign in as yourself again first):

```bash
aws iam delete-access-key --user-name versus-quickstart --access-key-id "$OLD_KEY_ID"
```

## Uninstall

An account from the config file shows From config and has no remove
button. Remove Versus instead.

Option A, from `examples/quickstart/aws`:

```bash
docker compose down -v
```

Option B:

```bash
helm uninstall versus-incident -n versus
kubectl delete namespace versus
```

Then delete the key, the policy and the user. Sign in as yourself first,
not with the quickstart key:

```bash
QUICKSTART_KEY_ID="$AWS_ACCESS_KEY_ID"
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
aws iam delete-access-key --user-name versus-quickstart --access-key-id "$QUICKSTART_KEY_ID"
aws iam delete-user-policy --user-name versus-quickstart --policy-name versus-quickstart
aws iam delete-user --user-name versus-quickstart
```

Check that the user is gone. The answer is `NoSuchEntity`:

```bash
aws iam get-user --user-name versus-quickstart
```
