# Power Pilot apps

An app store for Power Pilot devices, and the source of what is in it. For now that is one app: **Power Pilot Lifeline**.

Lifeline is a second way into the system of a client, for when the normal tunnel or Power Pilot itself does not work anymore. It repairs what it can by itself, and it lets us in so nobody has to drive there.

Based on nothing but Go, `golang.org/x/crypto` and `github.com/coder/websocket`. Not affiliated with or endorsed by the Open Home Foundation or Nabu Casa.

## How it works

```
operator ── ssh ──► tunnel (newt) ───────────────► Lifeline on the device     direct
operator ── ssh ──► our service ◄── calls out ──── Lifeline on the device     when the tunnel is down
```

Everything an operator does goes through SSH, from his computer to the device, with his own key. The app has a very small SSH server in it: no shell, no password, only a fixed list of commands and two web pages to forward to.

Every ten minutes the app calls our service. If an operator waits there, the app connects out to the service, which joins the two and passes bytes on. It can't read or change them.

| Who is taken over | What that gives |
|---|---|
| The service | Sees the state of devices, can hide one or let us wait. No command, no way in |
| The tunnel, or a login of it | The same, and the Lifeline page, which has no buttons and no secrets |
| Another app on the device | The same |
| The key of an operator | Everything. So use hardware keys, see [SETUP](docs/SETUP.md) |
| This repository or the image registry | Everything, after an update. So nobody else can write to it, see [SETUP](docs/SETUP.md#3-publish) |

## What is where

| Folder | What |
|---|---|
| `lifeline/` | What the Supervisor reads: settings, texts, icon, AppArmor profile |
| `src/cmd/` | Three programs: `lifeline-app` on the device, `lifeline-server` for the service, `lifeline` for operators |
| `src/internal/` | `access` is the SSH server, `command` the list of commands, `app` the rest of the app with the repair rules in `repair.go`, `relay` the service |
| `images/` | The two images. There is no shell in them |
| `trust/` | Who may connect, and which service to call. Built into the images |
| `docs/SETUP.md` | How to set it up, and how to use it every day |

## Test

```bash
./test.sh           # everything but the images, under a minute
images/test.sh      # builds the images and lets them work together, some minutes
```

Both use throw-away keys, a fake Supervisor and the real `ssh` program. They don't touch your own keys.

## Release

1. **Actions > Publish > Run workflow** on `main`, with the new version, and approve it. That tests, publishes and signs the images, and makes a release with the operator tool.
2. **Devices do not get it yet.** Make a pull request that changes `version` in [lifeline/config.yaml](lifeline/config.yaml) and has a line in [lifeline/CHANGELOG.md](lifeline/CHANGELOG.md). Merging it is what brings the version to the devices: they install what is on `main`. In this order, as a device that sees a version without an image shows an error.
3. Put the new version of the service on its server, see [SETUP](docs/SETUP.md#2-run-the-service).

Not in the same week as an update of the tunnel app. If one of the two goes wrong, the other one is the way to repair it.

A new operator key or address in `trust/` also needs a release of both images.
