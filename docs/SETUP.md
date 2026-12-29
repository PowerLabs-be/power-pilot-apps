# Setting up and using Lifeline

For the owner of Power Pilot. Do the steps in this order the first time.

1. [Make two operator keys](#1-make-two-operator-keys)
2. [Run the service](#2-run-the-service)
3. [Publish](#3-publish)
4. [Install it at a client](#4-install-it-at-a-client)
5. [Point the tunnel at it](#5-point-the-tunnel-at-it)
6. [Every day](#6-every-day)
7. [A key is lost or stolen](#7-a-key-is-lost-or-stolen)

## 1. Make two operator keys

Whoever has an operator key can do anything on every device. So use hardware keys (a YubiKey for example), and make two: one to use, one in a safe place somewhere else. With only one, losing it means losing the lifeline of every client.

```bash
ssh-keygen -t ed25519-sk -O verify-required -C kristof-key-1 -f ~/.ssh/lifeline-1
```

Do the same with the second key: `kristof-key-2`, `lifeline-2`. The name after `-C` is what clients see on their page. `verify-required` makes the key ask for its PIN on this computer. The device itself only checks that somebody touched the key.

The ssh of macOS can't use hardware keys. Install the one of Homebrew first (`brew install openssh`), and check with `which ssh` that you get that one.

Put both **public** keys, the lines in the files that end in `.pub`, in [trust/operators](../trust/operators). Never put a private key in this repository.

A normal key (`-t ed25519`, with a passphrase) works too, but can be copied by whoever gets into your computer.

## 2. Run the service

It needs little: one small server with Docker, a name, and a certificate. Choose another provider than the one of the tunnel server, and preferably a domain at another registrar. If the two share something, they also go down together.

Put its address in [trust/servers](../trust/servers), like `https://lifeline.example.org`. A second line is a fallback on another domain. It can point to the same server: that helps when the first domain has a problem.

[Publish](#3-publish) first, because the keys are built into the image. Then, on the server, a `compose.yaml` with [Caddy](https://caddyserver.com) in front, which gets the certificate by itself:

```yaml
services:
  lifeline:
    image: ghcr.io/powerlabs-be/power-pilot-lifeline-server:1.0.0
    restart: unless-stopped
    read_only: true
    cap_drop: [ALL]
    environment:
      TRUSTED_PROXIES: "1"
    volumes:
      - lifeline:/data
  caddy:
    image: caddy:2
    restart: unless-stopped
    command: caddy reverse-proxy --from lifeline.example.org --to lifeline:8080
    ports: ["80:80", "443:443"]
    volumes:
      - caddy:/data
volumes:
  lifeline:
  caddy:
```

`docker compose up -d`, and then `docker compose logs lifeline` shows the key of the service:

```
0 devices, key of the service: SHA256:...
```

Write that down, the operator tool needs it. The key is in the volume `lifeline`. When that is gone, the service makes a new one and you do `lifeline setup` again. Devices don't notice.

| Setting | Meaning |
|---|---|
| `TRUSTED_PROXIES` | How many proxies are in front, 0 when there is none. Too high, and anybody can pretend to be another address |
| `PORT` | 8080 when empty |
| `TLS_CERT`, `TLS_KEY` | Files, to do TLS without a proxy. Restart the service after a new certificate |
| `DATA_DIR` | `/data` when empty |

Run one, never two for the same address: a waiting operator and his device have to meet in the same one. On Cloud Run that means at most one instance, one that never sleeps, a request timeout of 60 minutes, and a volume for `/data`. We did not try Cloud Run.

Let something outside check `https://lifeline.example.org/healthz`, and mail you when it stops saying `ok`.

## 3. Publish

Once, on GitHub:

- Make the repository `PowerLabs-be/power-pilot-apps`, public, and push. **Its address can't change later**: devices that installed the app get no updates then.
- **Settings > Environments**: make `release`, with yourself as required reviewer, and only for the branch `main`.
- **Settings > Rules**: nobody can force push to `main` or delete it.
- Two-step login with a hardware key for everybody in the organization. Who can publish here can run anything on every device.

Then **Actions > Publish > Run workflow**, version `1.0.0`. It stops when there is no operator or no service in `trust/`. The first time, make both packages public: in the organization, **Packages**, the package, **Package settings > Change visibility**.

For later versions see [Release](../README.md#release).

## 4. Install it at a client

In Power Pilot: **Settings > Apps > App store**, the menu with the three dots, **Repositories**, and add `https://github.com/PowerLabs-be/power-pilot-apps`. Type it exactly like that: with another spelling, the app gets another name.

Install **Power Pilot Lifeline** and start it. The first time it switches on its own start on boot, watchdog and updates.

Do the same for the tunnel app: switch on **Start on boot** and **Watchdog**. It has to start without waiting for Core, so look in its `config.yaml` for `startup: initialize` or `system`.

Open the page of Lifeline. Compare the device ID there with the one you add:

```bash
lifeline list                                  # the device is there as (new), within a minute
lifeline add jan-peeters ABCD-EFGH-IJKL-2345   # the ID from the page of the client
lifeline run jan-peeters status
```

Typing the ID from the page is what makes this safe. The tool refuses when the service gives the key of another device. Copying the ID from `lifeline list` skips that check.

Tell the client what Lifeline is, and that the page shows every visit and lets him switch everything off.

## 5. Point the tunnel at it

Lifeline has no open port in the home. The tunnel app reaches it by its name on the device. The page of the app in Power Pilot has an address that ends in something like `c84625cf_lifeline`. With `-` in place of `_` that is the name: `c84625cf-lifeline`.

| In Pangolin | Target | What for |
|---|---|---|
| A raw TCP resource | `c84625cf-lifeline:8022` | `lifeline run jan status --via tunnel.example.org:<port>`, at once and also when our service is down |
| An HTTP resource, with a rule that lets `/alive` through without login | `c84625cf-lifeline:8099` | Fill in `https://<its address>/alive` as **Address to check the tunnel**. Lifeline then tests the whole way every five minutes |

A raw TCP resource needs `allow_raw_resources` in the settings of Pangolin, and has no login of Pangolin in front of it. That is fine here: without an operator key nobody gets past the SSH of Lifeline.

Every device needs a TCP port of its own on the tunnel server. When that is too much work, leave it out: the way through our service always works.

While you are there, make newt itself safer: `DISABLE_SSH=true` and `DISABLE_CLIENTS=true`, not on the network of the host, and Pangolin 1.28.0 or newer.

## 6. Every day

Get `lifeline` for your computer from the [releases](https://github.com/PowerLabs-be/power-pilot-apps/releases), and once:

```bash
lifeline setup https://lifeline.example.org SHA256:... --key ~/.ssh/lifeline-1
```

With a key in 1Password: `--key` with the file of the **public** key, and `--agent` with the socket of 1Password.

| You want | Do |
|---|---|
| See all devices | `lifeline list` |
| Know what is wrong | `lifeline run jan diagnose` |
| See the screens of the client | `lifeline open jan` |
| Restart the tunnel | `lifeline run jan restart-tunnel` |
| Restart Core | `lifeline run jan restart-core` |
| All commands | `lifeline run jan help` |

Without `--via` the tool waits until the device calls: 12 minutes at most when all is well, 2 or 3 when something is broken. After that it calls every minute for half an hour, so the next commands are quick.

**Core does not come up**, in this order:

1. `status`. When the Supervisor is still starting it waits for Core, 10 to 25 minutes, and refuses almost everything.
2. `diagnose`, and read the log of Core.
3. `restart-core`.
4. `safe-mode`: Core without custom integrations. Our own integration still runs in it.
5. `core-version 2026.12.3`: another version. An older one may not understand the data of a newer one. Then restore the backup from before the update, on the page of Core.
6. `hold-core` when the Supervisor keeps waiting: the device restarts and leaves Core off. A minute later the Supervisor listens again. Use `safe-mode` or `core-version` then, and at the end always `release-core`. Without that, Core stays off at the next restart.

What Lifeline can't solve: no power, no internet, a new Wi-Fi password, a broken disk, or a Supervisor that does not start.

**After a restore of a full backup, or on a new device**, Lifeline makes a new key and so gets a new ID. That is on purpose, a backup could end up on a second device. Do `lifeline remove jan` and `lifeline add` again. The old ID disappears from the list after half a year, or at once with `ssh -F ~/.config/lifeline/ssh_config lifeline-service forget <ID>`.

**`TWO BOXES USE THIS ID`** in the list means that somebody copied a disk. Remove Lifeline on the copy and install it again.

Your clients are only in `~/.config/lifeline` on your computer. Include that folder in your backup.

## 7. A key is lost or stolen

**Lost**: use the other one. Make a new one, change `trust/operators`, and publish both images. The devices take the new version by themselves, after one to two days: the Supervisor waits a day with every update.

**Stolen**, or you are not sure:

1. Stop the service, and switch off the TCP resources in Pangolin. Nobody gets to a device now, also not the thief.
2. Take the line of that key out of `trust/operators`, publish both images, and change the version in `lifeline/config.yaml`.
3. Start the new service. It doesn't know the stolen key, so the thief can't get to devices through it anymore.
4. The devices themselves accept the key until they have the new version of the app, after one to two days. `lifeline list` shows which version each has. To do it at once: `lifeline open jan`, and update Lifeline in **Settings > Apps**.
5. Switch the TCP resources on again when all devices are done. On the page of a client you see if the key was used.

**The service was taken over**: nobody can command a device through it. Stop it, and start a new one with an empty volume. `lifeline setup` again with the new key.
