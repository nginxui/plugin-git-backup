# Git Backup

A plugin for [Nginx UI](https://github.com/0xJacky/nginx-ui) that keeps the
nginx configuration in a Git repository. Every change becomes a commit that
names the files it touched, so the repository is both a backup and a readable
history.

* Plugin id: `com.nginxui.git-backup`
* Requires Nginx UI 3.1.0 or newer
* Works with any Git server that speaks HTTPS or SSH. No `git` executable is
  needed on the machine of Nginx UI.

## What it does

* Commits `nginx.conf`, every `*.conf` file and the files in `sites-available`
  and `streams-available` to a folder of a repository, and pushes the commit.
* Runs about ten seconds after a site is saved, renamed or deleted and after
  nginx is reloaded. Changes made in one go become one commit.
* Runs on a schedule too, every hour by default. This finds changes made
  outside Nginx UI.
* Removes files from the repository that were deleted on the server. They stay
  in the history.
* Commits only when something changed.
* Leaves everything else in the repository alone: other folders, and files in
  its own folder that are not nginx configuration, such as a `README.md`.
* Never force pushes. When someone else pushed in the meantime, the change is
  made again on top of their commit.

### What it does not do

**It never applies anything from the repository to nginx.** The backup goes one
way, from the server to Git. A pull or GitOps mode is left out on purpose: it
would bypass the checks Nginx UI makes before a configuration goes live.
[Restoring](#restoring) is a manual step.

## Setup

Create a **private** repository for the backup. It may be empty. A repository
of its own keeps the download small and the rights of the credentials narrow.

### With HTTPS and an access token

1. Create an access token that can write to this one repository:
   * GitHub: a fine-grained personal access token for the repository with the
     permission *Contents: Read and write*.
   * GitLab: a project access token with the scope `write_repository` and the
     role *Maintainer*. *Developer* is enough for a branch that is not
     protected.
   * Gitea and Forgejo: an access token with the scope `write:repository`.
2. In Nginx UI open **Plugins**, install **Git Backup**, approve its
   permissions and open its settings.
3. Fill in the **Repository URL** (`https://host/owner/repository.git`), the
   **User name** and the **Access token**.
4. Press **Test**. The answer should be *Connected with write access*.
5. Press **Save**. The first backup runs within a few seconds, and a
   notification says that the backup is set up.

A server with a certificate of a private authority also needs the **CA
certificate** of that authority. Certificate verification cannot be turned off.

### With SSH and a deploy key

1. Create a key for this purpose only, on any machine:

   ```sh
   ssh-keygen -t ed25519 -N '' -C nginx-ui-backup -f nginx-ui-backup
   ```

2. Add `nginx-ui-backup.pub` to the repository as a deploy key **with write
   access**.
3. In the settings of the plugin fill in the **Repository URL**
   (`git@host:owner/repository.git`, or `ssh://git@host:2222/owner/repository.git`
   for another port) and paste the whole file `nginx-ui-backup` into **SSH
   private key**. Line breaks lost while pasting are no problem.
4. Confirm the server, see below.
5. Press **Test**, then **Save**.

#### The SSH host key

The plugin only talks to a server whose host key you confirmed. Without that,
someone in the network could pose as your Git server and receive your
configuration. Enter one of these into **SSH host key**, one per line:

* the SHA256 fingerprint, such as `SHA256:...`
* a `known_hosts` line, such as `git.example.com ssh-ed25519 AAAA...`
* the public host key alone, such as `ssh-ed25519 AAAA...`

Where to get it:

* The large providers publish their fingerprints in their documentation. Look
  for "SSH key fingerprints".
* On a server of your own, run
  `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on that server.
* Leave the field empty and press **Test**: the message shows the fingerprint
  the server presents. Compare it with one of the sources above before you
  enter it.

The key is only offered to the server after the host key matched.

### Several servers

Give every server its own folder, such as `servers/web-1`. Two servers with the
same folder would keep overwriting each other.

When settings are synced between the nodes of a cluster, use
`servers/{hostname}`: the plugin puts in the host name of each machine. In a
container that is the container id unless you set a host name, so set one
(`docker run --hostname web-1`), otherwise a new container starts a new folder.

## Settings

| Setting | Key | Default | Meaning |
| --- | --- | --- | --- |
| Repository URL | `repository_url` | | `https://`, `http://` or `ssh://` address, or `git@host:path`. Do not put credentials into it. `http://` sends the token unencrypted, use it in a trusted network only. |
| Branch | `branch` | `main` | Created by the first backup when it does not exist, without a connection to the other branches. |
| Folder | `folder` | `nginx` | Folder in the repository. `{hostname}` stands for the host name. Empty means the top of the repository. |
| User name (HTTPS) | `username` | | Name of the account the token belongs to. Most providers look at the token only; `git` is sent when it is empty. |
| Access token (HTTPS) | `token` | | Token or password. |
| SSH private key | `ssh_private_key` | | OpenSSH or PEM format. |
| SSH key passphrase | `ssh_passphrase` | | Only for an encrypted key. |
| SSH host key | `ssh_known_hosts` | | See [The SSH host key](#the-ssh-host-key). |
| CA certificate (HTTPS) | `ca_certificate` | | Trusted in addition to those of the system. |
| HTTP proxy | `http_proxy` | | Optional proxy URL for HTTP(S) Git requests, for example `http://proxy.example.com:8080`. Use only a trusted proxy. Proxy authentication is not supported; usernames and passwords in proxy URLs are rejected. Stored as a secret. |
| Back up after changes | `backup_on_change` | on | Also covers nginx reloads. |
| Schedule | `schedule` | `0 * * * *` | Five field cron expression or `@every <duration>`, at least one minute. Empty turns it off. |
| Commit author name | `author_name` | `Nginx UI` | |
| Commit author email | `author_email` | `nginx-ui@localhost` | |

When you change the repository URL, Nginx UI asks for the token, proxy URL or
key again. Changing the proxy URL also requires the token again. That way
nobody can send a stored secret to another server or proxy. When you move from
HTTPS to SSH or back, clear the secret you no longer need. The HTTP proxy
setting does not apply to SSH connections.

**Back up now:** reload nginx in Nginx UI. The backup follows after ten seconds.

## Permissions

| Permission | Why it is needed |
| --- | --- |
| `nginx.config.read` | To read the configuration files. |
| `network` | To connect to the Git server you enter, through your proxy if you set one. The plugin contacts nothing else. |
| `cron` | To run on the schedule you set. |
| `notify` | To tell you about failures, recoveries and files that are left out. |

## Secrets

Nginx UI hands over configuration files only. The plugin never reads the nginx
directory itself, so certificates, private keys and password files next to the
configuration stay where they are. On top of that it checks every file and
leaves out one that

* holds a private key or password hashes, whatever its name is, or
* is named like a key or a password file (`*.key`, `*.p12`, `*.pfx`, `*.jks`,
  `*htpasswd*`).

A notification names these files. If an earlier version of the file is in the
repository, it stays there.

**The plugin cannot recognise a secret written into a directive**, such as an
API key in `proxy_set_header Authorization "Bearer ..."`. Keep the repository
private, or move such lines into a file outside `sites-available` and
`streams-available` whose name does not end in `.conf`, and `include` it.

The token, the key and the passphrase are stored encrypted by Nginx UI. The
plugin keeps them in memory only and never writes them to its files, the log or
a notification.

## Failures

* A server that is down or answers with an error is tried again after 1, 2, 5
  and 10 minutes and then every 30 minutes. A notification comes when the first
  retry failed too, so a short interruption goes unnoticed.
* A wrong token, key, host key or address is reported at once and tried again
  only at the next change or schedule, so an account is not locked.
* There is one notification for each series of failures and one when the backup
  works again.
* When Nginx UI cannot read the configuration, nothing is deleted from the
  repository.

## Restoring

The files have the same paths as in the nginx configuration directory. Get them
with `git`, or download them from the web page of the repository.

```sh
git clone git@git.example.com:ops/nginx-backup.git && cd nginx-backup

# What happened to a site?
git log --stat -- nginx/sites-available/example.com

# Bring back an older version of it.
git show <commit>:nginx/sites-available/example.com > /etc/nginx/sites-available/example.com
nginx -t && nginx -s reload
```

You can also paste the old content into the editor of Nginx UI, which checks it
before it goes live. Certificates, keys and password files are not in the
repository and have to come from elsewhere, for example from the backup of
Nginx UI itself.

## Limits

* `sites-enabled` and `streams-enabled` hold symbolic links and are not backed
  up, so the repository does not say which sites are enabled.
* Nginx UI hands over at most 1 MiB per file. A larger file is named in a
  notification and left out.
* Nginx UI has no event for a change that neither concerns a site nor reloads
  nginx, such as saving a disabled stream. The schedule picks it up.
* The plugin downloads the newest commit of the branch, without history. That
  may be at most 256 MiB.
* Commits are not signed and are pushed directly. A branch whose protection
  asks for signatures or reviews cannot be used.
* Git LFS and submodules of the repository are kept but not used.

## Troubleshooting

The log of the plugin is on its page in Nginx UI.

| Message | What to do |
| --- | --- |
| rejected the user name or token (401) | The token expired, was revoked or is incomplete. |
| refused access (403) | The token may read but not write. Give it write access to the contents of the repository. |
| does not exist, or the credentials give no access to it | Check the address. Many providers answer this way to a valid token without rights for the repository. |
| signed by an unknown authority | Enter the CA certificate of your server. |
| host key is not confirmed yet / does not match | See [The SSH host key](#the-ssh-host-key). If the key changed without an announcement, ask the operator of the server before you enter the new one. |
| does not accept the SSH key | The public key is not in the repository, or the address names the wrong user. Most servers use `git`. |
| refused the push | A branch protection or a hook of the server stands in the way. Choose another branch. |
| redirects to another server | Enter the address the message names. The credentials are never sent there by themselves. |

## Supported platforms

Linux on amd64, arm64, 386, arm (ARMv5 and newer), riscv64, loong64, mips,
mipsle, mips64 and mips64le, macOS on amd64 and arm64, and Windows on amd64,
arm64 and 386.

## Development

```sh
go test ./...            # starts real Git servers, needs git
./build.sh --host-only   # dist/com.nginxui.git-backup-<version>-<platform>.tar.gz
nginx-ui plugin lint dist/com.nginxui.git-backup-*.tar.gz
```

`plugin.json` is written by hand. The texts of the settings form and the
notifications are translated in `locales/`; a test checks that every language
is complete.

## License

[AGPL-3.0-only](LICENSE)
