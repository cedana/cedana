# Security

This page describes what the daemon protects, what it expects from the host it runs on, and how to set up checkpoint signing.

## What the daemon trusts

The daemon runs as root and has no authentication of its own. Whoever can reach it can run, checkpoint and restore processes as any user. It relies on the host for access control:

| | Who may use it |
|---|---|
| Daemon socket (`/run/cedana.sock`) | Root only (`0660 root:root`). Access to the socket is root access, as with `docker.sock`. |
| TCP and VSOCK addresses | Anyone who can connect. Use them only on a network you trust. |
| Door socket (`/run/cedana/door.sock`, on a node of a cluster) | Root only (`0600`). Cedana reaches the cluster's spoke through it. |
| Config (`/etc/cedana/config.json`) | Root writes it, every user can read it. Once `cedana login` has put the machine's login in it, only root can. If you put storage credentials in it, make it readable by root alone too. |

A user who is not root runs `cedana` with `sudo`, or without the daemon (`--no-server`), where everything runs as that user with that user's privileges.

## Credentials

A node of a cluster holds no Cedana credential: it reaches the cluster's spoke through the door socket, and only the spoke has one. A machine in no cluster has its login in the config. The login, and AWS keys if you set them, stay in the daemon's config or environment. The config that the daemon hands on with a containerd or Podman container leaves them out, so nobody who can inspect the container sees them.

## Reading checkpoints through the daemon

Requests to read, list or delete a path through the daemon are served only for checkpoints: a checkpoint archive or a checkpoint directory, and the manifest beside it. Listing any other directory shows only the manifests in it. A link inside a checkpoint directory cannot lead a read out of it.

## GPU shared memory

A GPU controller keeps a shared memory segment and a run directory in `/dev/shm`. For a process or Slurm job they belong to the job's user and group and are closed to everyone else. A container reaches them through its own mounts, which other containers do not have.

## Checkpoint signing

A checkpoint is restored into a running process, so whoever can change its files can change what that process does. With signing, the daemon signs each checkpoint it writes and a restore refuses a checkpoint that is unsigned, signed by a key it does not trust, or changed since it was signed.

Signing is off unless you configure it.

### Set it up

1. Generate a key pair on a node that checkpoints:

    ```sh
    sudo cedana checkpoint keygen /etc/cedana/keys/signing
    ```

    This writes the private key to `/etc/cedana/keys/signing` and the public key to `/etc/cedana/keys/signing.pub`. The private key must be readable by its owner only.

2. On every node that checkpoints, set the private key. Every checkpoint is then signed:

    ```json
    {
      "checkpoint": {
        "signing_key": "/etc/cedana/keys/signing"
      }
    }
    ```

3. On every node that restores, set the public keys to trust and what to do with a checkpoint that fails:

    ```json
    {
      "checkpoint": {
        "trusted_keys": "/etc/cedana/keys/signing.pub",
        "signing": "require"
      }
    }
    ```

    `trusted_keys` is one public key file, or a directory of `*.pub` files when nodes sign with different keys.

4. Restart the daemon on each node.

Each setting has an environment variable, as every [configuration](../get-started/configuration.md) field does:

| Config (`checkpoint.*`) | Environment variable | Meaning |
|---|---|---|
| `signing_key` | `CEDANA_CHECKPOINT_SIGNING_KEY` | Private key. If set, every checkpoint is signed. |
| `trusted_keys` | `CEDANA_CHECKPOINT_TRUSTED_KEYS` | Public key file, or a directory of `*.pub`. |
| `signing` | `CEDANA_CHECKPOINT_SIGNING` | `off` (default), `warn` or `require`. |

### Modes

| `signing` | A checkpoint that fails verification |
|---|---|
| `off` | Is restored. Nothing is checked. |
| `warn` | Is restored, and the failure is logged. Use it to try signing out before you enforce it. |
| `require` | Is refused. |

### Check a checkpoint by hand

```sh
sudo cedana checkpoint verify /path/to/checkpoint
```

This reads every file of the checkpoint directory and of the checkpoints it was made on top of, and reports the first one that does not match its signature.

### Where signed checkpoints must live

A signature is checked before the checkpoint is read, so nobody else may be able to change the files in between.

- A signed checkpoint is left owned by root and writable by root only, whichever user the process ran as. That user can read it and cannot change or delete it.
- With `warn` or `require`, a restore accepts a checkpoint only if root alone can change it: its directory, the directories above it and the files in it. Keep `checkpoint.dir` in a directory that root owns.
- Without the daemon (`--no-server`) as a user that is not root, that user stands in for root: the checkpoint is left that user's, and a restore by that user accepts it.

### Limits

- A streamed checkpoint carries no signature, and `require` refuses it.
- An incremental GPU checkpoint is verified together with every checkpoint it was made on top of. All of them must be signed.
- The GPU plugin hashes its own files while it writes them and checks them while it reads them, so signing adds little time to large GPU checkpoints. This needs a GPU plugin of the same release as the daemon: with an older one the daemon hashes every file itself, which is slower.
- `checkpoint.signing` is not `gpu.verify`. That setting compares restored GPU state with digests taken at the dump, and involves no key.
