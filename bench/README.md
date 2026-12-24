# Load-testing harness

A small stdlib-only load generator for the code-execution-engine. Each worker
loops: `POST /submit` with a tiny sample program, then `GET /result/{id}` and
consumes the SSE stream until the terminal result event arrives, recording the
full submit-to-result end-to-end latency and whether the run succeeded (clean
exit, no timeout, no OOM).

## Prerequisites — a live instance

The harness needs a running engine (API + worker) plus Redis and a reachable
Docker daemon. Bring the stack up the same way the [main README](../README.md)
describes:

```bash
# from the repo root
docker compose up --build      # redis + api (:8080) + worker
```

or run it locally without compose:

```bash
make redis-start               # local redis:alpine container
make run                       # API + worker in one process (APP_MODE=both)
```

Note the port: `docker compose` exposes the API on `:8080` (the harness
default), while `make run` / the helper scripts default to `PORT=7800` — pass
`-url http://localhost:7800` in that case.

## Running

```bash
# from the repo root

# time-bounded run: 20 concurrent workers for 30 seconds
go run ./bench -concurrency 20 -duration 30s

# fixed total number of requests
go run ./bench -concurrency 20 -requests 500

# a different language (must exist in languages.json)
go run ./bench -lang javascript -concurrency 10 -duration 30s

# against a remote / auth-protected instance
go run ./bench -url https://exec.example.com -api-key "$API_KEY" -concurrency 20 -duration 30s
```

### Flags

| Flag | Default | Meaning |
|---|---|---|
| `-url` | `http://localhost:8080` | Base URL of the API |
| `-lang` | `python` | Language id to submit (built-in samples: python, golang, javascript, ruby, php, bash, perl, lua; others fall back to the python program) |
| `-concurrency` | `10` | Number of concurrent workers |
| `-duration` | _(unset)_ | How long to run, e.g. `30s`, `2m` |
| `-requests` | _(unset)_ | Total requests to send instead of running for a duration |
| `-api-key` | _(empty)_ | Sent via the `X-API-Key` header when the engine has `API_KEYS` configured |

`-duration` and `-requests` are mutually exclusive; provide exactly one.
`Ctrl-C` cancels early and still prints the stats gathered so far.

### Output

The harness prints total requests, successes/failures, error rate, throughput
(req/s over wall time), and p50/p95/p99/min/max end-to-end latency. Percentiles
are computed by sorting the collected samples and indexing (nearest-rank).

## Reading `/metrics`

The engine exposes Prometheus metrics at `GET /metrics`. While a run is in
flight, scrape it to correlate the client-side numbers above with server-side
behaviour:

```bash
curl -s http://localhost:8080/metrics | grep -E '^cee_|^# HELP cee_'
```

Useful series (see `internal/metrics`):

- `cee_jobs_total{outcome="completed|failed|timeout|oom"}` — job outcome counts;
  compare `failed`/`timeout`/`oom` against the harness error rate.
- `cee_job_execution_seconds` — histogram of in-sandbox execution time. This is
  the container run time only; the harness latency additionally includes queue
  wait + submit/SSE round-trips, so harness p95 ≥ this histogram's p95.
- `cee_queue_depth` — current job-queue depth; if this climbs during a run, the
  worker pool (`MAX_WORKERS`) is saturated and throughput is queue-bound.

## Results

Each request submits a tiny Python program and waits for its output. Measured on 24 December 2026 by the
[benchmark workflow](../.github/workflows/bench.yml) on a GitHub Actions runner (4 vCPUs, 15 GB, Docker 28.0.4), with
the load generator on the same machine.

A new container for every run (the default):

| Clients | Workers | Programs/s | p50 | p95 | p99 | Failed |
|---|---|---|---|---|---|---|
| 1 | 4 | 9.0 | 108 ms | 118 ms | 199 ms | 0 of 40 |
| 4 | 4 | 23.4 | 167 ms | 202 ms | 211 ms | 0 of 120 |
| 10 | 10 | 25.7 | 386 ms | 452 ms | 488 ms | 0 of 200 |
| 50 | 10 | 25.3 | 1.9 s | 2.1 s | 2.2 s | 0 of 300 |
| 500 | 10 | 25.3 | 19.4 s | 19.9 s | 20.0 s | 0 of 1000 |

Throughput levels off at about 25 programs a second on this machine. More clients do not slow it down or cause
failures; they wait longer in the queue.

With the warm pool (10 idle containers):

| Clients | Workers | Programs/s | p50 | p95 | p99 | Failed |
|---|---|---|---|---|---|---|
| 1 | 4 | 11.5 | 83 ms | 133 ms | 142 ms | 0 of 40 |
| 10 | 10 | 15.2 | 650 ms | 910 ms | 1.2 s | 0 of 200 |

The pool helps an idle server (83 ms instead of 108 ms) but hurts a busy one, where refilling it competes with the
jobs. That is why it is off by default.
