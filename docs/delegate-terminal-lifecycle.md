# Delegate terminal cancellation

Foreground terminal calls observe their execution context and wait for process
exit on cancellation. Background shells started by a delegated executor are
scoped to that invocation. The executor waits for them before returning and
uses the terminal's existing termination and forced-stop path on cancellation.
Ordinary background terminals outside delegates keep their existing lifetime.
Unix process groups do not contain processes that deliberately detach.
