---
name: run-stack
description: Start gcp-local, aws-local or github-local from this checkout so Andre (or a browser check) can use the console, then stop it. Use whenever asked to run, start, open or show the stack or its console, before anything else.
---

# Run the stack from source

Start it right away. Don't wait for a test run to finish first.

## 1. Is one already running?

```sh
curl -fsS -o /dev/null http://localhost:9000/_gcp-local/ && echo "gcp-local up"
curl -fsS -o /dev/null http://localhost:4566/_aws-local/health && echo "aws-local up"
curl -fsS -o /dev/null http://localhost:9900/_github-local/ && echo "github-local up"
```

If one answers, it may be an installed binary, not this checkout. `gcp-local status` shows its pid;
ask before stopping it.

## 2. Build and start

Build into the session's scratchpad directory (`$SCRATCH` below), then start with
`run_in_background` (start runs in the foreground):

```sh
go build -o "$SCRATCH/gcp-local" ./cmd/gcp-local && "$SCRATCH/gcp-local" start
go build -o "$SCRATCH/aws-local" ./cmd/aws-local && "$SCRATCH/aws-local" start
go build -o "$SCRATCH/github-local" ./cmd/github-local && "$SCRATCH/github-local" start
```

This uses Andre's normal state (`~/.gcp-local`, `~/.aws-local`, `~/.github-local`). For a clean,
throwaway stack, or when the default ports are taken, set a home and ports:
`GCP_LOCAL_HOME=$SCRATCH/gcp GCP_LOCAL_PORT_BASE=19000`,
`AWS_LOCAL_HOME=$SCRATCH/aws AWS_LOCAL_PORT=14566`,
`GITHUB_LOCAL_HOME=$SCRATCH/github GITHUB_LOCAL_PORT=19900`.

The console needs no Node: it's embedded from `pkg/console/dist`. If `web/` has changes, run
`npm run build` in `web/` first, or the console shows the last committed build.

## 3. Hand over

Give the URL once it answers:

- gcp-local: http://localhost:9000/_gcp-local/
- aws-local: http://localhost:4566/_aws-local/
- github-local: http://localhost:9900/_github-local/

To fill it with resources, apply a copy of an example. The wrapper writes its override file and
`gcp-local.tfstate` into the config's directory, so never run it inside `examples/`:

```sh
cp -R examples/gcp/terraform/storage "$SCRATCH/storage" && cd "$SCRATCH/storage"
"$SCRATCH/gcp-local" terraform init && "$SCRATCH/gcp-local" terraform apply -auto-approve
```

## 4. Stop

`<binary> stop` with the same environment, or stop the background task. Check nothing is left on the
ports (`lsof -nP -iTCP -sTCP:LISTEN | grep -- -local`).
