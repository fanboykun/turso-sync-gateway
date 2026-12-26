# Install and run as a service

Everything lives in **one folder that you choose**: the programs, the config, and
all data. The service only points to it.

```text
/opt/app1-gateway/          any folder, any name
├── turso-sync-gateway      the gateway
├── tursodb                 stores the data; the gateway runs it
├── gateway.yaml            the config
├── admin.token             for your app's server
├── data/                   tenants and their databases
└── backups/                one folder per day
```

One folder is one gateway for one app. A second app gets its own folder.

## Requirements

| You need | Details |
| --- | --- |
| **Linux** with glibc 2.35 or later | Ubuntu 22.04, Debian 12, Fedora 36, RHEL 10, or newer. Not Alpine: tursodb does not run there. Check with `ldd --version`. x86-64 or ARM64. For others, see [macOS and Windows](#macos-and-windows). |
| `curl`, `tar`, `xz` | On Debian and Ubuntu: `sudo apt install curl tar xz-utils` |
| For the service: **systemd** and `sudo` | The gateway itself runs without root rights. |
| For HTTPS: a **domain name** that points to the machine, ports 80 and 443 open | Not needed if you use a tunnel, or only test on one machine. |
| Memory and disk | About 40 MB of memory when idle, more with many or large databases. The programs take 120 MB of disk; plan for your data, plus the backups. |

## Step 1: Choose the folder

For a server, `/opt/app1-gateway` is a good choice. To try it out, a folder in your
home works just as well.

```sh
DIR=/opt/app1-gateway
sudo mkdir -p "$DIR"
sudo chown "$USER" "$DIR"
cd "$DIR"
```

You own the folder, so no later step needs `sudo` except the service itself. All
commands below are run **in this folder**.

## Step 2: Put the two programs in it

**The gateway.** Once there is a release:

```sh
arch=amd64   # or arm64
base=https://github.com/fanboykun/turso-sync-gateway/releases/latest/download
curl -fLO "$base/turso-sync-gateway-linux-$arch"
curl -fLO "$base/SHA256SUMS"
sha256sum --check --ignore-missing SHA256SUMS
mv "turso-sync-gateway-linux-$arch" turso-sync-gateway
```

Until then, build it. In a copy of this repository, on any computer with `make` and
the Go version named in `go.mod`, run `make release`, and copy
`dist/turso-sync-gateway-linux-amd64` into the folder as `turso-sync-gateway`:

```sh
scp dist/turso-sync-gateway-linux-amd64 you@server:/opt/app1-gateway/turso-sync-gateway
```

**tursodb:**

```sh
name=turso_cli-$(uname -m)-unknown-linux-gnu
base=https://github.com/tursodatabase/turso/releases/download/v0.8.4
curl -fLO "$base/$name.tar.xz"
curl -fLO "$base/$name.tar.xz.sha256"
sha256sum --check "$name.tar.xz.sha256"
tar xJf "$name.tar.xz" --strip-components=1 "$name/tursodb"
```

Use the version that matches your app's sync SDK. 0.8.4 and 0.9.0-pre.9 are
tested; it must be 0.8.0 or later. You can delete the downloaded archive.

**Check:** both programs run.

```sh
chmod +x turso-sync-gateway tursodb
./turso-sync-gateway version
./tursodb --version
```

## Step 3: Create the config

```sh
./turso-sync-gateway init --listen 127.0.0.1:8081 --public-url https://app1-sync.example.com
```

Use your own address. This writes `gateway.yaml` and `admin.token` into the folder.
Open `gateway.yaml` and look through it: it is short and explains itself. Set your
`timezone`, and if your app has **no server of its own**, turn on `signup` and
`clients` at the end. All settings are in [configuration](configuration.md).

**Check:**

```sh
./turso-sync-gateway check-config
```

## Step 4: Start it once by hand

```sh
./turso-sync-gateway serve
```

After a moment it says `tursodb is running`. In a second terminal:

```sh
curl http://127.0.0.1:8081/readyz
```

It prints `{"status":"ok"}`. Stop the gateway with Ctrl-C.

To try it on your own computer, this is all you need: go on with
[your app](integration.md).

## Step 5: Make it a service

The gateway writes the service file for you. It has the paths of your folder, and
runs as you, not as root. Have a look at it first:

```sh
./turso-sync-gateway service-file
```

Then install it and start it. `app1-gateway` is the service's name:

```sh
./turso-sync-gateway service-file | sudo tee /etc/systemd/system/app1-gateway.service > /dev/null
sudo systemctl daemon-reload
sudo systemctl enable --now app1-gateway
```

From now on it starts with the machine and restarts if it fails.

**Check:**

```sh
sleep 2
systemctl is-active app1-gateway
curl -s http://127.0.0.1:8081/readyz
```

It prints `active` and `{"status":"ok"}`. If not, see [Troubleshooting](#troubleshooting).

Run step 5 again if you move the folder, or put `data` or `backups` elsewhere: the
service may write only to the folders named in its file.

## Step 6: Add HTTPS

Tokens must not travel over plain HTTP, and phones refuse it. The simplest way is
[Caddy](https://caddyserver.com/docs/install), which gets the certificate by itself.
Install it, then:

```sh
sudo tee -a /etc/caddy/Caddyfile > /dev/null <<'CADDY'
app1-sync.example.com {
	reverse_proxy 127.0.0.1:8081
}
CADDY
sudo systemctl restart caddy
```

Use your own name. For nginx, Cloudflare Tunnel or another gateway in front, see
[deployment](deployment.md).

**Check** from another computer:

```sh
curl https://app1-sync.example.com/healthz
```

It prints `{"status":"ok"}`.

## Step 7: Try it with a tenant

```sh
./turso-sync-gateway tenant create --name test
```

```text
tenant:   test
role:     owner
sync url: https://app1-sync.example.com/db/test/1
token:    tsg_...
```

**Check** that this token can write and read. Copy it into the first line:

```sh
TOKEN=tsg_...
run() { curl -s "https://app1-sync.example.com/db/test/1/v2/pipeline" -H "Authorization: Bearer $TOKEN" -d "{\"requests\":[{\"type\":\"execute\",\"stmt\":{\"sql\":\"$1\"}}]}"; echo; }
run "CREATE TABLE hello (word TEXT)"
run "INSERT INTO hello VALUES ('it works')"
run "SELECT word FROM hello"
```

The last answer contains `it works`. (With `clients.sql: sync`, `SELECT` is
refused; that is what the setting is for.)

The gateway cannot delete a tenant yet. Block the test tenant instead:

```sh
./turso-sync-gateway tenant disable --name test
```

## Step 8: Make sure there are backups

One is made every night. Make one now to see that it works:

```sh
curl -s -X POST http://127.0.0.1:8081/v1/admin/backups -H "Authorization: Bearer $(cat admin.token)"
ls -R backups
```

**Copy that folder to another machine regularly**, for example with `rsync` or
`restic`. On the same disk, a broken disk takes both.

The gateway is ready. Next: [connect your app](integration.md).

## Everyday commands

In the folder:

| To | Run |
| --- | --- |
| List tenants | `./turso-sync-gateway tenant list` |
| List a tenant's devices | `./turso-sync-gateway client list --tenant T` |
| Let a device in | `./turso-sync-gateway invite create --tenant T --short` |
| Remove a device | `./turso-sync-gateway client revoke --tenant T --id c_...` |
| Restore a tenant | `./turso-sync-gateway tenant restore --name T --file F`, see [backups and restores](deployment.md#backups-and-restores) |
| See all commands | `./turso-sync-gateway help` |

Anywhere:

| To | Run |
| --- | --- |
| See the log | `journalctl -u app1-gateway -f` (some systems need `sudo`) |
| Restart after a config change | `sudo systemctl restart app1-gateway` |
| Stop | `sudo systemctl stop app1-gateway` |

Run the gateway's own commands as the folder's owner, **not with `sudo`**, or files
can end up with the wrong owner.

## A second app

Do the same again with another folder, port, address and service name. The two share
nothing: a token of one does not work on the other.

## Upgrade

1. Make a backup, as in step 8.
2. Get the new file as in step 2, but call it `new`.
3. Put it in place and restart:

   ```sh
   chmod +x new
   mv new turso-sync-gateway
   sudo systemctl restart app1-gateway
   ```

4. Check, as in step 5.

Devices notice only a short interruption and sync again by themselves. Before you
upgrade **tursodb**, read [how tursodb behaves](tursodb-behaviour.md) and try the
new version with your app.

## Move or uninstall

To **move** it, stop the service, move the whole folder, and do step 5 again.

To **uninstall** it, remove the service. The folder with all data stays until you
delete it yourself:

```sh
sudo systemctl disable --now app1-gateway
sudo rm /etc/systemd/system/app1-gateway.service
sudo systemctl daemon-reload
```

## Troubleshooting

Start with the log: `journalctl -u app1-gateway -n 50`

| You see | Cause and fix |
| --- | --- |
| `tursodb not found` | Put `tursodb` in the folder, as in step 2. |
| `GLIBC_2.35' not found` | The system is too old for tursodb. See the requirements. |
| `address already in use` | Another program has the port, or the gateway from step 4 still runs. Change `listen`, and the proxy with it. |
| `another gateway is already using` | It runs already, perhaps in another terminal. |
| `permission denied`, or `attempt to write a readonly database` | A command was run with `sudo`. In the folder: `sudo chown -R "$USER" .` |
| `field ... not found in type` | A misspelt or misplaced setting in `gateway.yaml`. |
| `read-only file system` | `data` or `backups` was moved. Do step 5 again. |
| `status=203/EXEC` on Fedora or RHEL | SELinux does not let services run programs from home folders. Use a folder in `/opt`, and run `sudo restorecon -R` on it. |
| 502 from the proxy | The gateway is not running, or the proxy has the wrong port. |
| `/readyz` says `unavailable` | tursodb is starting or keeps stopping. The log says why. |
| 401 on every request | The proxy removes the `Authorization` header, or the token is of another gateway. |

For more detail set `log: {level: debug}`. That also logs tursodb's own output,
which can contain data, so turn it off again.

## A separate user for the service

Optional, for servers that several people or programs use. Give the folder to a user
that can do nothing else, and name it when you write the service file:

```text
sudo useradd --system --shell /usr/sbin/nologin app1-gateway
sudo chown -R app1-gateway: /opt/app1-gateway
sudo -u app1-gateway ./turso-sync-gateway service-file | sudo tee /etc/systemd/system/app1-gateway.service
```

Then run the gateway's commands with `sudo -u app1-gateway` in front.

## macOS and Windows

Steps 1 to 4 are the same, with the files for your system. The tests run on Linux and
Windows. The macOS build is not tested, and only Linux is tested as a service.

**macOS.** `service-file` prints a launchd file there (not tested):

```text
./turso-sync-gateway service-file --name app1-gateway | sudo tee /Library/LaunchDaemons/app1-gateway.plist
sudo launchctl bootstrap system /Library/LaunchDaemons/app1-gateway.plist
```

The log is `gateway.log` in the folder. The programs are not signed; if macOS blocks
one that you downloaded with a browser, run `xattr -d com.apple.quarantine <file>`.

**Windows.** Run `turso-sync-gateway.exe serve` in a terminal. It cannot be a Windows
service yet: Windows would end it by force and leave tursodb running. For a server,
use Linux or WSL 2.
