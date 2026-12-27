# Migration to v1.4.40

The images of v1.4.40 are smaller and safer: they hold only Versus, without a
shell or other tools. Versus now runs as user `65532` in the container. Before, it
ran as `root`, so `root` owns the files it saved.

With the Helm chart, you only [upgrade](#upgrade), unless you changed
`podSecurityContext` in your values or build your own image from Versus.

With Docker, Docker Compose or your own Kubernetes manifest:

1. Back up your data folder or your database.
2. If you read log files, [move the position file](#the-position-in-a-log-file).
3. If you mount something at `/app/data`,
   [give Versus its files](#the-data-folder).
4. Check your [mounted files and health checks](#mounted-files-and-health-checks).
5. [Upgrade](#upgrade).

Do steps 1 to 3 while Versus is stopped. If you already set the user yourself,
with `user` in Compose or `runAsUser` in Kubernetes, Versus keeps running as that
user. You can then skip steps 2 and 3.

Coming from a version before v1.4.39? Follow the
[v1.4.39 guide](/migration/migration-v1.4.39.md) first.

## The position in a log file

Do this if you use the [file source](/agent/data-sources/file.md) without
`cursor_path`. Versus saves how far it has read in `.versus-cursor-<name>`, next
to the log. `<name>` is the name of the source. User `65532` usually can't write
to that folder, so move the file to the data folder.

**Check before.** The position file is in the folder of the log:

```bash
ls -la <log folder>
```

Use the file name that you see here in the next command. If there is no such
file, skip the copy and only set `cursor_path`.

**Fix.** Stop Versus and copy the file to the volume that you mount at
`/app/data`:

```bash
docker run --rm -v <log folder>:/logs:ro -v <volume>:/data busybox \
  install -o 65532 -g 65532 -m 0644 /logs/.versus-cursor-<name> /data/<name>.cursor
```

Then add `cursor_path` to the source in `agent_sources.yaml`, and keep its other
settings:

```yaml
sources:
  - name: <name>
    type: file
    file:
      cursor_path: /app/data/<name>.cursor
```

In Kubernetes, run the `install` command in the Pod of the next section, with the
folder of the log mounted at `/logs`.

If you mount nothing at `/app/data`, mount a new volume there first. Then follow
these steps and those for [the data folder](#the-data-folder).

**Check after.** Once v1.4.40 runs, the number in the file grows with the log:

```bash
docker run --rm -v <volume>:/data busybox cat /data/<name>.cursor
```

If you set `cursor_path` but skip the copy, Versus starts at the end of the log
and never reads the lines written while it was stopped. With
`from_beginning: true` it reads the whole log again.

If you skip both, Versus reads new lines but can't save its position. The log
says `cursor save failed`, and after each restart Versus reads the same lines
again.

## The data folder

Do this if you mount a volume or a folder at `/app/data`.

With Docker or Docker Compose:

1. **Check before.** Find the name of your volume with `docker volume ls`, then
   count the files that Versus can't change. For a folder on your machine, use its
   full path in place of `<volume>`.

   ```bash
   docker run --rm -v <volume>:/data busybox find /data ! -user 65532 | wc -l
   ```

2. **Fix.** If the count is not 0, stop Versus and give it the files:

   ```bash
   docker run --rm -v <volume>:/data busybox chown -R 65532:65532 /data
   ```

3. **Check after.** Count again. The count is 0. Now deploy v1.4.40.

For a folder on your machine, use `sudo` from now on to edit the files in it,
such as runbooks.

With your own Kubernetes manifest, or a Helm chart with your own
`podSecurityContext`:

1. Stop Versus and wait until its Pod is gone:

   ```bash
   kubectl -n <namespace> scale deployment/<versus> --replicas=0
   kubectl -n <namespace> get pods
   ```

2. Save this Pod as `versus-files.yaml`. `<claim>` is the
   PersistentVolumeClaim that you mount at `/app/data`.

   ```yaml
   apiVersion: v1
   kind: Pod
   metadata:
     name: versus-files
   spec:
     restartPolicy: Never
     automountServiceAccountToken: false
     securityContext:
       runAsUser: 0
     containers:
       - name: files
         image: busybox
         command: ["sleep", "3600"]
         volumeMounts:
           - name: data
             mountPath: /data
     volumes:
       - name: data
         persistentVolumeClaim:
           claimName: <claim>
   ```

3. Start it. It runs as `root`, so if your namespace refuses such Pods, ask an
   administrator to allow it for this step:

   ```bash
   kubectl -n <namespace> apply -f versus-files.yaml
   kubectl -n <namespace> wait --for=condition=Ready pod/versus-files --timeout=2m
   ```

4. **Check before.** Count the files that Versus can't change:

   ```bash
   kubectl -n <namespace> exec versus-files -- sh -c 'find /data ! -user 65532 | wc -l'
   ```

5. **Fix.** If the count is not 0, give Versus the files:

   ```bash
   kubectl -n <namespace> exec versus-files -- chown -R 65532:65532 /data
   ```

6. **Check after.** Run step 4 again. The count is 0. Then delete the Pod:

   ```bash
   kubectl -n <namespace> delete pod versus-files
   ```

   If an administrator allowed `root` Pods for this step, ask them to undo it.

7. Set the user and group of the Pod in your manifest, then deploy v1.4.40 with
   `replicas: 1`:

   ```yaml
   spec:
     template:
       spec:
         securityContext:
           runAsUser: 65532
           runAsGroup: 65532
           fsGroup: 65532
   ```

   With the Helm chart, remove your own `podSecurityContext` from your values and
   upgrade the release instead. The chart sets the same user and group.

Setting `fsGroup` alone is not enough: Versus must own its Kubernetes evidence
file.

At the end, send a test alert, restart Versus, and find the alert on the
**Incidents** page.

What happens if you skip this depends on the files in the folder:

| The folder holds | What happens |
|---|---|
| `kubernetes-evidence.sqlite`, saved by the Kubernetes connector | Versus doesn't start and sends no alerts. The log says `storage: unsafe non-regular file`. |
| Other files only | Versus starts and sends alerts, but can't save them. New incidents are missing from the list, and what the agent learns is lost. The log says `permission denied`. |

## Mounted files and health checks

| If you | Do this |
|---|---|
| Mount a file that holds a password, token, webhook URL, private key or cloud credentials, such as `config.yaml` | Let only Versus read it: `sudo chown 65532:65532 <file>`, then `sudo chmod 0400 <file>`. If other programs use the file too, do this with a copy and mount the copy. |
| Mount templates or public certificates | Let every user read them: `chmod o+r <file>`, and `chmod o+rx <folder>` for a mounted folder. |
| Mount logs | Give Versus the group that can read them. `stat -c %g <file>` shows its number. Add `--group-add <number>` to `docker run`, or `group_add: ["<number>"]` to the service in Compose. In Kubernetes, add it to `supplementalGroups` of the Pod. If the group can't read the logs, run `chmod g+r <file>` first. Mount the logs read-only (`:ro`). |
| Mount files under `/root`, such as `/root/.aws` | Mount them under `/home/nonroot`, such as `/home/nonroot/.aws`. |
| Run a health check with `wget` or `curl` in the Versus container | Run it in a second container, as below. |
| Build your own image `FROM` Versus with `RUN` | Do the `RUN` steps in an earlier build stage with its own base image, then `COPY` the result into the Versus stage. |
| Start Versus through a shell, such as `entrypoint: ["/bin/sh", "-c", ...]` | Remove that `entrypoint`. Do the preparation in a second service that runs first and shares a volume with Versus. |
| Use a port below 1024 in your own Kubernetes manifest | Set a higher `port` in `config.yaml`, and let the Service map the old port to it with `targetPort`. |
| Open a shell in the container | Start one beside it: `docker run --rm -it --network container:<versus> busybox`. |

This Compose health check asks Versus from a second container:

```yaml
services:
  versus-health:
    image: busybox
    command: ["sleep", "infinity"]
    init: true
    depends_on: [versus]
    healthcheck:
      test: ["CMD", "wget", "-qO-", "http://versus:3000/healthz"]
      interval: 10s
      timeout: 3s
      retries: 5
```

Remove the `healthcheck` of the `versus` service. Services that wait for Versus
to be healthy now wait for `versus-health`.

**Check.** Run `docker compose ps`: `versus-health` is `healthy`. If you skip
this, Compose shows Versus as `unhealthy`, and services that wait for it don't
start.

## Upgrade

Deploy v1.4.40, send a test alert and check that it arrives.

## Rolling back

If you mount a volume or a folder at `/app/data`, run v1.4.39 as the user that owns
it now. If you mount nothing there, run v1.4.39 as you did before.

- Docker: add `--user 65532:65532 -e HOME=/home/nonroot` to `docker run`.
- Compose: add `user: "65532:65532"` to the service, and `HOME: /home/nonroot` to
  its `environment`.
- Kubernetes: keep the `securityContext` with user `65532`, and add the
  environment variable `HOME` with the value `/home/nonroot`.

`HOME` lets v1.4.39 find files such as `/home/nonroot/.aws`. If you skip this and
the folder holds `kubernetes-evidence.sqlite`, v1.4.39 doesn't start.

If v1.4.39 ran as `root` in between, repeat the steps for
[the data folder](#the-data-folder) when you upgrade to v1.4.40 again.
