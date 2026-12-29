# Cedana Containerd Plugin

Adds containerd support for Cedana.

## Usage

See [checkpoint/restore containerd](../../docs/guides/containerd.md).

## Dependencies

- **runc plugin**: libcedana-runc.so (or **crun plugin**: libcedana-crun.so, for containers that run on crun)
- **oci-runtime plugin**: cedana-oci-runtime, see [cedana-oci-runtime](https://github.com/cedana/cedana-oci-runtime)
