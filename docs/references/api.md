---
icon: book
cover:
  light: ../.gitbook/assets/banner-references-light.png
  dark: ../.gitbook/assets/banner-references-dark.png
coverY: 0
layout:
  width: default
  cover:
    visible: true
    size: hero
    mask: none
  title:
    visible: true
  description:
    visible: true
  tableOfContents:
    visible: true
  outline:
    visible: true
  pagination:
    visible: true
  metadata:
    visible: true
  tags:
    visible: true
  actions:
    visible: true
  anchors:
    visible: true
---

## API reference

### gRPC

The Cedana daemon exposes a gRPC interface. Please check [daemon.proto](https://github.com/cedana/cedana-api/blob/main/cedana/daemon/daemon.proto). The CLI is simply a client of the daemon and uses this API.

### SDK

For Golang, we export a friendly [client package](https://github.com/cedana/cedana/tree/main/pkg/client), which has good defaults.

For other languages, you can directly import SDKs from our [Buf respository](https://buf.build/cedana/cedana/sdks/main:protobuf).
