Interleave finds race conditions in apps that use Postgres, and proves them by replaying two requests with forced timing.

**Docker** (amd64 and arm64):

```
docker run --rm ghcr.io/gauriiiiiiiiiiii/interleave --help
```

**Binaries** for Linux and for Macs with Apple silicon are attached. The Linux ones need glibc 2.36 or newer. The macOS one is not signed, so macOS asks before it runs.

**From source**, with Go 1.26 and a C compiler:

```
go install github.com/gauriiiiiiiiiiii/InterLeave/cmd/interleave@latest
```

This is a tool for development and CI, not for production. Start with the [README](https://github.com/gauriiiiiiiiiiii/InterLeave#readme).
