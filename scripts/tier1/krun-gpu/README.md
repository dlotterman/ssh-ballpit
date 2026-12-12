# Experimental krun GPU bundle

See [the tier1 approval guide](../../../docs/tier1.md#gpu-in-krun).

Run `build.sh` as an unprivileged user on the inference host.

`build.sh` creates a separate user-owned runtime bundle. It intentionally does
not run sudo or replace the system libkrun.
The administrator installs only the render-server executable at the fixed path
expected by the packaged krun. Each later rebuild requires that root-owned copy
to match the newly staged executable before the model helper starts the profile.

The build uses the host firmware at `/usr/lib64/libkrunfw.so.5.6.4`; its observed SHA-256 was:

```
5ec9c03e97e2f6df7817b702eb8bfbc090b36c14186b33ddef4a2e9bfccb1c24
```

A different host/firmware version requires a new compatibility check. The base
image and source downloads are pinned, but RPM repositories and Cargo resolution
are not a complete hermetic build. Keep the tested bundle while investigating
runtime compatibility. This directory is experimental until successful
krun/Venus inference and timing measurements are recorded.
