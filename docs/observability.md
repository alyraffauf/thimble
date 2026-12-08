# Observability and health checks

`thimble` exposes health probes and Prometheus metrics over an optional HTTP listener, and includes a built-in CLI probe for containers and scripts.

## Enable the HTTP listener

Set `daemon.health_addr` in `config.toml`, set `THIMBLE_DAEMON_HEALTH_ADDR`, or pass `--health-addr`:

```bash
thimble daemon --health-addr 127.0.0.1:8080
```

Three endpoints are served:

| Endpoint   | Purpose                                                                                                                                           |
| ---------- | ------------------------------------------------------------------------------------------------------------------------------------------------- |
| `/healthz` | Liveness probe. Returns `200 OK` while the daemon process is running.                                                                             |
| `/readyz`  | Readiness probe. Returns `200 OK` while watching Jetstream v2, and `503 Service Unavailable` during startup, stream errors, or shutdown draining. |
| `/metrics` | Prometheus exposition format with `thimble_*`, Go runtime, and process metrics.                                                                   |

## Probe without curl

Run `thimble healthcheck` to probe a running daemon without installing `curl` or `wget`:

```bash
# Liveness (/healthz)
thimble healthcheck

# Readiness (/readyz)
thimble healthcheck --ready

# Target an explicit address without reading config.toml
thimble healthcheck --addr 127.0.0.1:8080 --timeout 5s
```

## Graceful shutdown

When the daemon receives `SIGTERM`, it stops reading new Jetstream events immediately, flips `/readyz` to `503`, and gives in-flight reviews up to `daemon.shutdown_timeout` (default `45s`) to finish before cancelling them.

## Prometheus metrics

### Daemon, stream, and review metrics

| Group                    | Metrics                                                                                                                                                                                                                                                                                                                                  |
| ------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Process and build        | `thimble_up`, `thimble_build_info{version,go_version}`                                                                                                                                                                                                                                                                                   |
| Jetstream v2             | `thimble_jetstream_connected`, `thimble_jetstream_batches_total`, `thimble_jetstream_errors_total{kind}`, `thimble_jetstream_events_total{collection,outcome}`, `thimble_jetstream_cursor`, `thimble_jetstream_lag_seconds`                                                                                                              |
| Queue and reviews        | `thimble_review_queue_depth`, `thimble_reviews_in_flight`, `thimble_review_queue_rejected_total`, `thimble_reviews_total{trigger,outcome}`, `thimble_review_duration_seconds{trigger,outcome}`, `thimble_review_turns{provider,model}`, `thimble_review_sessions_resumed_total{provider,model}`, `thimble_comments_posted_total{action}` |
| LLM usage and tools      | `thimble_llm_tokens_total{provider,model,type}`, `thimble_llm_requests_total{provider,model,status}`, `thimble_llm_request_duration_seconds{provider,model}`, `thimble_agent_tool_calls_total{tool,status}`                                                                                                                              |
| Storage and attestations | `thimble_workspace_prepare_duration_seconds{status}`, `thimble_workspace_pruned_total{kind}`, `thimble_workspace_bytes_reclaimed_total`, `thimble_retention_pruned_rows_total{table}`, `thimble_attestations_retried_total`, `thimble_attestations_pending`                                                                              |

### Static analysis metrics

Static analysis exports dedicated metrics so you can measure analyzer cost and see how often the review agent uses analyzer leads:

- `thimble_static_analyzer_duration_seconds{tool}`, `thimble_static_analyzer_runs_total{tool,status}`, and `thimble_static_analyzer_findings_total{tool,lines}` report how long each analyzer took, whether it succeeded (`ok`, `failed`, or `unavailable`), and how many findings fell on changed versus unchanged lines.
- `thimble_static_analyzer_findings_cited_total{tool}` counts analyzer findings shown to the agent that overlap a finding in the posted review (same file, line ranges within two lines of each other). Divide it by `thimble_static_analyzer_findings_total{lines="changed"}` to measure the share the agent used.
- `thimble_review_findings_total{overlaps_analyzer}` splits line-anchored findings from posted full reviews by whether they overlap an analyzer finding (`true` or `false`). It counts only reviews where analysis ran.

Overlap is only a proxy. It shows that the agent reported the same location as an analyzer, not that the finding is correct.
