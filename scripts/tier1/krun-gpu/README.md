# Experimental krun GPU bundle

See [the tier1 approval guide](../../../docs/tier1.md#gpu-in-krun).

Build on **u6**, as its unprivileged `agent` user. The older u5 build-host
instructions do not apply: that hardware has been repurposed as u6.

`build.sh` creates a separate user-owned runtime bundle. It intentionally does
not run sudo or replace the system libkrun used by existing t3 agents.
The administrator installs only the render-server executable at the fixed path
expected by the packaged krun. Each later rebuild requires that root-owned copy
to match the newly staged executable before the model helper starts the profile.

The build uses the existing u6 firmware; its observed SHA-256 was:

```
5ec9c03e97e2f6df7817b702eb8bfbc090b36c14186b33ddef4a2e9bfccb1c24
```

A different host/firmware version requires a new compatibility check. The base
image and source downloads are pinned, but RPM repositories and Cargo resolution
are not a complete hermetic build. Keep the tested bundle while investigating
runtime compatibility. This directory is experimental until successful
krun/Venus inference and timing measurements are recorded.
