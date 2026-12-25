# Security

This page describes what the daemon protects, what it expects from the host it runs on, and how to set up checkpoint signing.

## What the daemon trusts

The daemon runs as root. On its socket, the kernel tells it which user is calling. Root may do everything. Any other user may do only what they could do themselves (see [below](#users-who-are-not-root)).

| | Who may use it |
|---|---|
| Daemon socket (`/run/cedana.sock`) | Every user of the machine, for processes of their own. With [`allow_users`](../get-started/configuration.md) `false`, root only (`0600`): the installers set that on the nodes of a cluster, where work goes through the scheduler. |
| VSOCK address | The host of the virtual machine that the daemon runs in, as root. The daemon has no network address. |
| Door socket (`/run/cedana/door.sock`, on a node of a cluster) | Root only (`0600`). Cedana reaches the cluster's spoke through it. |
| Config (`/etc/cedana/config.json`) | Root writes it, every user can read it. If you put storage credentials in it, make it readable by root alone. |
| Login (`/etc/cedana/login.json`) | Root only (`0600`). `cedana login` keeps the machine's login in it. |

## Users who are not root

Without `sudo`, a user can run a process as a job (`cedana run process`), hand over one that already runs (`cedana manage process`), and list, attach to, checkpoint, restore, kill and delete their own jobs. The daemon does it with that user's rights:

- A process runs as its user and in its user's groups, whatever the request says. The files a user names, such as a log, are opened with that user's rights.
- A checkpoint holds everything its processes had in memory, so all of them must be the user's. The daemon checks that once they are stopped, and refuses a job in which, say, `sudo` is running. The checkpoint then belongs to the user, and nobody else can read it (`0700`). It goes to `checkpoint.dir`.
- A restore runs in a process that has only the user's rights and the one capability CRIU needs, `CAP_CHECKPOINT_RESTORE`. It opens files by name, and those names are the user's to change, so it opens only what the user can. Open TCP connections come back closed.
- Another user's jobs look as if they did not exist.

Containers, processes with GPU support, open TCP connections that must survive, checkpoints in remote storage, `--dir`, `--name`, CRIU's other options, plugins and health checks need `sudo`.

Root restores a process's checkpoint with the rights of the user it belongs to, for the same reason. To have it restored as root, give it to root first (`chown -R root:root <path>`).

## Credentials

A node of a cluster holds no Cedana credential: it reaches the cluster's spoke through the door socket, and only the spoke has one. A machine in no cluster has its login in `login.json`. The login, and AWS keys if you set them, stay in the daemon's config or environment. The config that the daemon hands on with a containerd or Podman container leaves them out, so nobody who can inspect the container sees them.

## Reading checkpoints through the daemon

Requests to read, list or delete a path through the daemon are served only for checkpoints: a checkpoint archive or a checkpoint directory, and the manifest beside it. Listing any other directory shows only the manifests in it. A link inside a checkpoint directory cannot lead a read out of it.

## GPU shared memory

A GPU controller keeps a shared memory segment and a run directory in `/dev/shm`. For a process or Slurm job they belong to the job's user and group and are closed to everyone else. A container reaches them through its own mounts, which other containers do not have.

## Checkpoint signing

A checkpoint is restored into a running process, so whoever can change its files can change what that process does. With signing, the daemon signs each checkpoint it writes and a restore refuses a checkpoint that is unsigned, signed by a key it does not trust, or changed since it was signed.

Signing is off unless you configure it.

### Set it up

1. On a node that checkpoints, name a file for the private key, in a directory that exists, and restart the daemon:

    ```json
    {
      "checkpoint": {
        "signing_key": "/etc/cedana/signing-key"
      }
    }
    ```

    If there is no such file, the daemon creates the key pair as it starts: the private key there, readable by root only, and the public key beside it, at `/etc/cedana/signing-key.pub`. Its log says so. Every checkpoint is then signed.

2. Set `signing_key` on every other node that checkpoints. Each creates a key of its own, unless you copy the first node's private key there. A key on storage that nodes share is created once, by the first of them.

3. Copy the public keys to every node that restores, and say what to do with a checkpoint that fails:

    ```json
    {
      "checkpoint": {
        "trusted_keys": "/etc/cedana/trusted-keys",
        "signing": "require"
      }
    }
    ```

    `trusted_keys` is one public key file, or a directory of `*.pub` files when nodes sign with different keys.

4. Restart the daemon on those nodes.

The daemon never replaces a key. With a private key that it cannot read, that others can read, or that is gone while its public key is still there, every dump fails until you fix it. The daemon's log and the dump's error say why. A mistyped file name gives a new key, which nodes that restore do not trust: check the log for the key it created.

Each setting has an environment variable, as every [configuration](../get-started/configuration.md) field does:

| Config (`checkpoint.*`) | Environment variable | Meaning |
|---|---|---|
| `signing_key` | `CEDANA_CHECKPOINT_SIGNING_KEY` | Private key, created if there is none. If set, every checkpoint is signed. |
| `trusted_keys` | `CEDANA_CHECKPOINT_TRUSTED_KEYS` | Public key file, or a directory of `*.pub`. |
| `signing` | `CEDANA_CHECKPOINT_SIGNING` | `off` (default), `warn` or `require`. |

### Modes

| `signing` | A checkpoint that fails verification |
|---|---|
| `off` | Is restored. Nothing is checked. |
| `warn` | Is restored, and the failure is logged. Use it to try signing out before you enforce it. |
| `require` | Is refused. |

### Where signed checkpoints must live

A signature is checked before the checkpoint is read, so nobody else may be able to change the files in between.

- A signed checkpoint is left owned by root, and only root can read or change it, whichever user the process ran as. Only root can restore it then.
- With `warn` or `require`, a restore accepts a checkpoint only if root alone can change it: its directory, the directories above it and the files in it. Keep `checkpoint.dir` in a directory that root owns.
- Without the daemon (`--no-server`) as a user that is not root, that user stands in for root: the checkpoint is left that user's, and a restore by that user accepts it.

### Limits

- A streamed checkpoint carries no signature, and `require` refuses it.
- An incremental GPU checkpoint is verified together with every checkpoint it was made on top of. All of them must be signed.
- A signature covers a checkpoint from the moment it is signed. Until then the job's own user can change the files of their own checkpoint, including which checkpoint an incremental GPU one is restored on top of, so a signature is not a record of what that user's job held. Changes by anyone after signing are caught.
- The GPU plugin hashes its own files while it writes them and checks them while it reads them, so signing adds little time to large GPU checkpoints. This needs a GPU plugin of the same release as the daemon: with an older one the daemon hashes every file itself, which is slower.
- `checkpoint.signing` is not `gpu.verify`. That setting compares restored GPU state with digests taken at the dump, and involves no key.
