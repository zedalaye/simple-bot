# Deploying Simple Bot

Simple Bot has two parts, deployed separately:

| Part | Host | How it ships |
|------|------|--------------|
| **Trading bot** (bot + web UI) | bot server | Docker image built on your machine, pushed to Docker Hub, pulled on the server |
| **Notification relay** | public host | Hatchbox builds the image on the host from the repository |

## 1. Before you start

`master` must be up to date and its CI green:

```bash
git switch master
git pull --ff-only
git status                                              # nothing modified
gh run list --workflow CI --commit "$(git rev-parse HEAD)"   # "completed success"
```

## 2. Tag first

**Create and push the git tag before any image build or push.** The `Makefile` takes the image
version from `git describe --tags --always --dirty`:

| State of the checkout | Image tag |
|-----------------------|-----------|
| Clean, `HEAD` is tagged | `1.8.4-pre` |
| Commits since the last tag | `1.8.3-pre-17-g2eea4ff` |
| No tag at all | `2eea4ff` (commit hash) |
| Tracked files modified | any of the above plus `-dirty` |

Tags follow `X.Y.Z` or `X.Y.Z-pre`, without a `v` prefix. Pick the next one after the latest:

```bash
git tag --sort=-creatordate | head -5   # latest tags
git tag 1.8.4-pre                       # example: use your new version
git push origin 1.8.4-pre
git describe --tags --always --dirty    # must print exactly the new tag
```

## 3. Trading bot

### Build and push (on your machine)

```bash
make build-image   # deps-check, deps-verify, vulncheck, then docker build
make push-image    # pushes zedalaye/simple-bot:<version> and :latest
```

`deps-check` only lists available updates; `deps-verify` and `vulncheck` stop the build on
failure. If `go` or `govulncheck` is not in your `PATH`, run `mise exec -- make build-image`.
Don't commit or edit anything between the two commands: the version is recomputed by each.

### Update the server

`update` pulls the image only. The server keeps its own copies of `docker-compose.yml` and the
`./simple-bot` script, so if either changed since the deployed version, copy them over first:

```bash
# On your machine; <previous> is the tag currently in production
git diff --stat <previous> HEAD -- docker-compose.yml simple-bot
scp docker-compose.yml simple-bot <server>:<bot-directory>/
```

The web UI needs `WEBUI_PASSWORD` in `storage/<instance>/.env` on the server; without it, it answers
503 to every request (the bot itself is not affected).

Then, on the server, from the bot directory:

```bash
./simple-bot okx backup    # database backup (needs sqlite3 on the server)
./simple-bot okx update    # pull :latest, then recreate the containers
```

`./simple-bot all backup` and `./simple-bot all update` do the same for **every directory under
`storage/`**. Use them only if all those instances should be running: `all update` also starts an
instance that was stopped on purpose.

Always go through `./simple-bot`; a bare `docker compose` runs without `EXCHANGE` and creates
stray containers.

### Check

```bash
./simple-bot all status                      # bot-okx and webui-okx are "Up"
./simple-bot okx run simple-bot version      # prints the new tag
./simple-bot okx logs                        # follows the logs, Ctrl+C to quit
```

In the logs, look for `Starting Simple Bot <version>` and `Starting Simple Bot Web <version>`,
and no errors afterwards. `logs` takes one instance at a time (`all logs` is refused).

## 4. Notification relay

**Trigger a Hatchbox deployment of `master`.** Nothing to build or push yourself. Hatchbox runs
[`.hatchbox/build`](../.hatchbox/build):

```bash
docker compose -f docker-compose.relay.yml down || true
docker compose -f docker-compose.relay.yml up -d
```

`pull_policy: build` in `docker-compose.relay.yml` makes `up` build the image on the host. The
secrets (`RELAY_INGEST_TOKEN`, `RELAY_API_TOKEN`, `VAPID_*`) live in the Hatchbox application's
environment variables. **Never change the `VAPID_*` pair:** every phone subscription is tied to it.

Push subscriptions are stored in the named volume `relay-data` (`simple-bot-relay_relay-data` on
the host), mounted on `/data`. `down` keeps it and Compose creates it on the first `up`.
**Never run `down -v`:** it deletes the volume.

Then check:

- `https://<relay-host>/healthz` returns `{"status":"healthy"}`.
- The relay log shows `push: N abonnement(s) rechargé(s)` with no `push:` errors.

Nothing needs to be done on your phone. Each time the app opens, it sends its subscription to the
relay again, so opening it once repairs a lost subscription (deleted volume, or the first deployment
with this volume) or a changed VAPID pair. Changing `RELAY_API_TOKEN` drops every subscription taken
with the old token: sign in again on each phone and it re-subscribes. The event history is still lost on each redeployment.

Good to know:

- The relay is stopped *before* the new image is built: it is offline during the build, and stays
  offline if the build fails.
- The relay built by Hatchbox reports version `dev`, not the git tag.
- `make build-relay-image` and `make push-relay-image` exist but Hatchbox does not use them.

## 5. Testing against the exchange

> ⚠️ **The `test` subcommand places REAL ORDERS on your account, then cancels them.**
>
> After any update touching ccxt or networking, it is worth running, once the bot is updated. It
> is **never run without Pierre's explicit approval**, including by an AI agent or a script.
>
> ```bash
> ./simple-bot okx run simple-bot test   # on the server, only after approval
> ```
>
> It posts a post-only buy and sell, 1% away from the market price. If it fails, check on OKX
> that no test order was left open.
>
> **ccxt is pinned to 4.5.78**: from 4.5.79 on, OKX rejects every authenticated request (see
> `go.mod`). Avoid `make deps-update`, which upgrades all dependencies, ccxt included.

## 6. Rolling back

### Trading bot

There is no rollback command, and `docker-compose.yml` always runs `:latest`. To go back to a
previous version, retag its image as `:latest` **on the server**:

```bash
docker pull zedalaye/simple-bot:<previous>
docker tag zedalaye/simple-bot:<previous> zedalaye/simple-bot:latest
./simple-bot okx up        # NOT "update", which would pull the faulty :latest again
./simple-bot okx run simple-bot version
```

- This only works if `<previous>` was pushed to Docker Hub.
- It is temporary: the next `pull` or `update` fetches Docker Hub's `:latest` again. Push a fixed
  version before using them.
- If `docker-compose.yml` or `./simple-bot` changed, copy the previous versions back too
  (`git show <previous>:docker-compose.yml`).
- Database migrations are not reverted. If the faulty version added one, check that the previous
  version can read the database. Restoring a backup is manual and loses every order recorded
  since it was taken.

### Notification relay

Hatchbox deploys `master`, so revert the faulty change there (`git revert`, through a pull
request) and trigger a new deployment. Then re-enable push notifications as above.
