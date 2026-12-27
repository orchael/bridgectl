# do-dev2 watchdog and global OOM evidence (2026-12-27)

This is an evidence record for issue #394. Times are UTC. No live service was
restarted or profiled while preparing this change.

| Time | Observation |
| --- | --- |
| 16:30:50 | systemd reported a 30-second watchdog timeout. Global OOM was observed by 16:33:40; the kernel killed a Go compile process at 16:39:30 (about 2.1 GiB RSS). |
| 18:33:23 | Global OOM preceded the 18:33:34 watchdog timeout. Container processes were killed at 18:42:06. |
| 19:17:20 | systemd reported another watchdog timeout. Global OOM was observed at 19:18:18; the kernel killed `golangci-lint` at 19:24:23 (about 1.9 GiB RSS). |

The host has four CPUs. Swap was 8/8 GiB used at the initial sample. Later
`vmstat` samples showed 39–62% CPU idle. The daemon cgroup was about 2 GiB
against a 4 GiB limit, without a cgroup OOM event. Watchdog timeout to restart
took about 7–9 minutes. These observations establish systemwide memory
pressure near the watchdog events, especially before the second timeout. They
do not identify a process responsible for historical 100% CPU, prove which
thread stalled the heartbeat, or establish that bridgectl exhausted its own
cgroup. A corrupt old telemetry retry is a plausible cost, not a demonstrated
cause of these timeouts.

The watchdog change bounds notification writes to one second, retries a
transiently lost readiness notification up to three times and stops the server
if readiness cannot reach systemd. It keeps journal diagnostics and startup
output off the heartbeat and signal-handling paths. The server logger has a
bounded asynchronous queue so a blocked journal cannot prevent cleanup;
records can be dropped while the queue is full. The consumer reports the count
when the journal resumes, including when cleanup flushes the queue. Cleanup waits up to one second for queued logs to flush;
the CLI's readiness error output is also bounded to one second. Heartbeat delay or notification failure is logged with sampled host available memory, free swap, and daemon RSS where
Linux procfs is available. Samples are taken after a delay or failure, so they
cannot reconstruct resource levels at the instant of a previous timeout.
Neither the 30-second watchdog interval nor the unit's resource limits change.

The isolated CI fixtures in `cmd/bridgectl/server_watchdog_test.go` fill a
throwaway Unix datagram receiver and block a synthetic journal writer. They
verify bounded notification writes, continued heartbeat scheduling, and an
actual isolated server shutdown under those conditions. They do not recreate global OOM or prove systemd behavior
under host-wide memory exhaustion. A disposable VM with its own systemd user
manager, state directory, sockets, and no live credentials is required for
that integration check. Resource exhaustion must be limited to that VM.

Session recovery remains a separate protocol issue. Bridge's authoritative
snapshot is capped at 500 rows and interprets omitted running rows as stopped.
Consequently, emitting failed history in a truncated snapshot can misclassify
other sessions; sending overflow events can also create revision gaps if an
event is lost before acknowledgement. The draft recovery implementation was
preserved at `08482d2` and removed from the watchdog PR pending a complete
reconciliation contract and isolated Bridge acceptance.
