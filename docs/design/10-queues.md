# 10 — Queues (SQS-like, on NATS JetStream)

Managed message queues: a user creates a queue in the console, gets
credentials for it, and applications in a VPC send, receive and delete
messages with at-least-once delivery, a visibility timeout and a dead-letter
queue. The service a user asks for when they say "give me an SQS queue": the
shape of Amazon SQS, on one Kumo node, stored and delivered by
[NATS JetStream](https://docs.nats.io/nats-concepts/jetstream).

As with every module, Kumo mimics SQS's **vocabulary and UX, not its API**
(AGENTS.md): applications speak NATS, with a client library from the NATS
project, and Kumo is the control plane.

## 0. Status

**Approved 2026-11-29; not started.** The owner took every recommendation of
§11. Build it one M10 task at a time, in order, starting with the M10.0 spike,
whose findings correct this document before anything is built on it.

### Scope of the first version

- **Create** a standard queue: name, visibility timeout, retention period,
  default delay, maximum message size, and optionally a dead-letter queue with
  a maximum receive count.
- **Send, receive, delete** from applications in a VPC, through NATS, with
  credentials Kumo issues (§5). Long polling, batches of up to 10.
- **Visibility timeout** per queue, extended or shortened per message by the
  receiver (`ChangeMessageVisibility` in SQS terms).
- **Delay**: a queue default and a per-message delay, up to 15 minutes.
- **Dead-letter queue and redrive**: a message received more than the
  queue's maximum receive count moves to its dead-letter queue; the console
  moves it back.
- **Purge** a queue.
- **Monitoring**: messages available, in flight and delayed, and the oldest
  message's age, per queue.
- **Console**: the Queues pages, with a send-and-receive panel for trying a
  queue, the connection details and client examples.

Not in v1 (§9): FIFO queues and message groups, an HTTP data-plane API,
cross-node replication, encryption at rest, per-message attributes beyond
NATS headers, SNS-style fan-out, and Lambda-style triggers.

## 1. Shape

Approved (Q1, A): **the NATS server runs inside kumod**, as a
library (`github.com/nats-io/nats-server/v2/server`), with JetStream on and its
files under `$KUMO_DATA_DIR/queues/`.

```
                    ┌──────────────── VPC (one libvirt network) ────────────────┐
 instance in a VPC  │                                                           │
  app (nats.go,  ───┼──▶ queues.<vpc>:4222  ── the VPC's gateway, the host ──┐   │
  nats.py, ...)     │                                                     │   │
                    └─────────────────────────────────────────────────────┼───┘
 kumod (the host)                                                         ▼
   ├── internal/queue: Broker interface
   │     ├── embedded NATS server (JetStream, file store) ◀── one listener, :4222
   │     │     account KUMO_QUEUES: one stream + one pull consumer per queue
   │     │     users: one per access key, permissions on its queues' subjects only
   │     └── fake (tests, KUMO_QUEUES=fake)
   ├── service/queue: queues, access keys, the dead-letter mover, stats
   └── SQLite: queue settings, key records (bcrypt hashes only), grants
```

- **Single binary, zero external services stays true** (AGENTS rule 6): the
  server is a Go library compiled into kumod, pure Go, so `CGO_ENABLED=0` holds.
- **SQLite is the truth for what exists, NATS for what is in it.** At start,
  kumod builds the server's accounts and users from SQLite, then makes sure each
  queue's stream and consumer exist with the settings in its row. A stream with
  no row is reported in `/system/orphans`, never deleted.
- **The cost of embedding:** a kumod restart, an upgrade included, is a
  restart of the broker. Messages are on disk and survive; connected clients see
  a few seconds' disconnect and the NATS libraries reconnect by themselves. Q1
  lists the alternatives.

## 2. Configuration

| Variable | Default | Meaning |
|---|---|---|
| `KUMO_QUEUES` | `off` | the module: `on`, `off` or `fake`; off makes every `/sqs` route answer `503` and starts no listener (Q5) |
| `KUMO_QUEUES_LISTEN` | `0.0.0.0:4222` | the NATS client listener; guests reach it at their VPC's gateway (Q7) |
| `KUMO_QUEUES_DATA_DIR` | `$KUMO_DATA_DIR/queues` | JetStream's file store |
| `KUMO_QUEUES_MAX_STORAGE` | `10GiB` | the most every queue together may hold on disk; a send past it is refused |
| `KUMO_QUEUES_MAX_MESSAGE` | `256KiB` | the ceiling a queue's maximum message size may be set to, at most `1MiB` |

`/system/info` gains `queues {enabled, listen, storage {used, max}}`; `kumod
doctor` checks the data directory, the port, and that a VPC's gateway can
reach the listener.

## 3. Data model

Migration `0010_queues.sql`:

- `queues`: `id` (`que-` + 17 hex, Q4), `name` (unique, 1-80 of
  `[A-Za-z0-9_-]`), `visibility_timeout_s` (0-43200, default 30),
  `retention_s` (60-1209600, default 345600 = 4 days), `delay_s` (0-900),
  `max_message_bytes` (1 KiB to `KUMO_QUEUES_MAX_MESSAGE`),
  `dead_letter_queue_id` (nullable, another queue), `max_receive_count`
  (1-1000, set exactly with a dead-letter queue, by CHECK), `state`
  (`creating`, `active`, `deleting`), `created_by`, timestamps.
- `queue_access_keys`: `id` (`qak-` + 17 hex), `name`, `secret_hash` (bcrypt;
  the secret is shown once, as a key pair's private key is), `created_by`,
  timestamps.
- `queue_grants`: `access_key_id`, `queue_id`, `level` (`send`, `receive`,
  `send_receive`).

Tags use the generic table, as every resource does.

## 4. Mapping SQS onto JetStream

| SQS | JetStream |
|---|---|
| a queue | a stream `KQ_<id>`, **work-queue retention**, file storage, on the subject `kq.<id>`, with one durable pull consumer `receivers` shared by every receiver |
| retention period | the stream's `max_age` |
| maximum message size | the stream's `max_msg_size` |
| `SendMessage` | a publish to `kq.<id>`; JetStream's ack is the send's success |
| `ReceiveMessage` (long poll, batch) | a pull `fetch` of up to 10, waiting up to 20 s |
| visibility timeout | the consumer's `ack_wait` |
| `ChangeMessageVisibility` | longer: an in-progress ack, which restarts `ack_wait`; visible after N seconds: a negative ack with a delay; now: a plain negative ack |
| `DeleteMessage` | an ack: a work-queue stream drops an acked message |
| `ApproximateReceiveCount` | the delivery count in the message's metadata |
| `DelaySeconds` | message schedules (`allow_msg_schedules`, nats-server 2.12+, ADR-51): the message is published to the queue's subject at its time (to verify in M10.0) |
| dead-letter queue, `maxReceiveCount` | the consumer's `max_deliver`, plus the mover below |
| purge | a stream purge |
| available / in flight / delayed | the consumer's pending and ack-pending counts; the schedule count |

**The dead-letter mover.** JetStream has no dead-letter queue: a message past
`max_deliver` stays in a work-queue stream, unacked, and the server publishes
an advisory on `$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.<stream>.<consumer>`
naming its sequence. Advisories are not stored, so kumod captures them in a
stream of its own (`KQ_ADVISORIES`), and a mover reads that stream: it gets the
message by sequence, publishes it to the dead-letter queue's subject with
headers naming the source queue and the receive count, and only then deletes
it from the source. A crash between the two steps leaves a copy in both, which
is at-least-once, the same promise every queue makes. **Redrive** is the
reverse, from the console.

## 5. Access keys

As object storage does (`06-object-storage.md` §5): an **access key** is a
NATS user with a generated secret, granted per queue at a level:

- `send`: publish to `kq.<id>`;
- `receive`: fetch from the queue's consumer and ack, nak and in-progress its
  messages (`$JS.API.CONSUMER.MSG.NEXT.KQ_<id>.receivers` and `$JS.ACK.KQ_<id>.>`);
- `send_receive`: both.

A key never gets the JetStream management API: it cannot create, change or
delete a stream or a consumer. The secret is shown once and stored only as a
bcrypt hash, which NATS accepts as a user's password. A change of grants
reloads the server's users in place. The console offers a ready
**credentials file** with the URL and the key, and examples for the NATS
libraries in Go, Python and JavaScript.

Admins manage queues and keys; viewers see queues, their settings and their
counts, and never a secret or a message body.

## 6. Security

- **No anonymous access.** Every connection authenticates; the system account
  and kumod's own internal connection are not reachable over the network.
- **Network:** the listener is reachable from every VPC through its gateway
  (`queues.<vpc>`, a DNS record on each VPC's network). An isolated VPC can
  reach its gateway too, unlike object storage, which goes over NAT. Q7 asks
  whether the LAN may reach it as well.
- **Plain TCP until TLS lands** (the M5 TLS task), the same caveat object
  storage has: the credentials travel in the clear inside the host.
- **Bounds:** the stream limits make a queue's size, a message's size and the
  node's total storage hard limits enforced by the server, not by Kumo.
- **Message bodies are never logged**, and the console's receive panel only
  shows bodies to admins.

## 7. API (`/api/v1/sqs`)

| Method and path | Who | What |
|---|---|---|
| `GET /sqs/queues` | any | list, paged, with the counts |
| `POST /sqs/queues` | admin | create; `201` (a stream is created in milliseconds, no task) |
| `GET /sqs/queues/{id}` | any | detail with settings and counts |
| `PATCH /sqs/queues/{id}` | admin | change settings and the dead-letter queue |
| `DELETE /sqs/queues/{id}` | admin | delete; `409` while it is another queue's dead-letter queue |
| `POST /sqs/queues/{id}/purge` | admin | purge; `202` with a task |
| `POST /sqs/queues/{id}/redrive` | admin | move a dead-letter queue's messages back to their source queues; `202` with a task |
| `POST /sqs/queues/{id}/messages` | admin | the console's send panel |
| `POST /sqs/queues/{id}/messages/receive` | admin | the console's receive panel: receive, and delete or release what was shown |
| `GET`, `POST /sqs/access-keys`, `GET`, `PATCH`, `DELETE /sqs/access-keys/{id}` | admin (reads: any, no secret) | the keys and their grants; the create answers the secret once |

The two message endpoints are for trying a queue from the console, bounded to
10 messages and 256 KiB, not a data plane for applications (Q2).

## 8. Console

A **Queues** section (Services: "Application integration"):

- the queues table: name, available, in flight, delayed, oldest message's age,
  dead-letter queue;
- create, with the defaults SQS users expect and the dead-letter queue picker;
- detail: settings, monitoring counts polled every 5 s, **Send and receive**,
  **Connect** (URL, the access keys granted, client examples), purge and redrive
  modals;
- access keys: table, create (secret shown once, with the credentials file),
  grants, delete.

Status mapping in `03-frontend.md`, as for every module.

## 9. What this leaves room for

- **FIFO queues**: message groups as subjects of the stream, deduplication by
  `Nats-Msg-Id` within the stream's duplicate window. Ordering per group with
  parallelism across groups is the hard part and deserves its own design.
- **An HTTP data-plane API** in kumod, for clients that cannot speak NATS.
- **Topics (SNS-like)**: fan-out is NATS's native model; a topic would be a
  stream with many consumers.
- **An external NATS server** (Q1, B), as a second backend of the same
  `Broker` interface, for operators who want the broker outside kumod.

## 10. Milestone (M10)

One task per PR, in order, each with acceptance criteria in `05-roadmap.md` once approved:

- **M10.0 Spike**: embed the chosen nats-server release in a throwaway test,
  and check every row of §4: work-queue streams with one shared pull
  consumer, `ack_wait` and in-progress acks, delayed negative acks,
  `max_deliver` and its advisory captured in a stream, message schedules,
  bcrypt users and a reload of permissions without dropping other
  connections. The findings correct this document before M10.1.
- **M10.1 Broker**: `internal/queue` (the `Broker` interface, the embedded
  implementation, the fake), start and stop with kumod, the startup rebuild
  from SQLite.
- **M10.2 Data model**: `0010_queues.sql`, the `que-` and `qak-` ids.
- **M10.3 Queues API**: create, list, detail, update, delete, purge, stats;
  `/system/info`, `kumod doctor`, `openapi.yaml`, `01-api.md`.
- **M10.4 Access keys**: keys, grants, the user reload, the credentials file.
- **M10.5 Dead-letter queues**: the advisory stream, the mover, redrive.
- **M10.6 Console**: the Queues pages.
- **M10.7 End to end**: on a real node, an instance in a VPC with the NATS
  Python client sends 1000 messages; receivers that never delete see them
  again after the visibility timeout; a message received more than the maximum
  count lands in the dead-letter queue and redrive returns it; a kumod restart
  keeps every message; a deleted key is refused at its next connection; a send
  key cannot receive; an isolated VPC reaches the queue. Playwright on the fake
  for the console journey.

## 11. Owner decisions

Answered 2026-11-29: **every recommendation (the bold option of each row) is
approved.** The rows keep the alternatives, so a later change of mind starts
from what was weighed.

| # | Question | Options (approved option first, in bold) |
|---|---|---|
| Q1 | Where does NATS run? | **A. Inside kumod**, as a library: single binary, on by default eventually, but a kumod restart restarts the broker. B. An external NATS server the operator runs, like RustFS: Kumo manages it through its operator JWTs; restarts are independent, at the cost of a second service to install. C. A NATS VM per queue, like a database: isolation, at a VM's cost for what is a few megabytes of server |
| Q2 | How do applications send and receive? | **NATS client libraries with Kumo-issued credentials**, plus the console's try-it panel. Or an HTTP send/receive API through kumod for every application, which puts every message through kumod |
| Q3 | Scope of v1 | **Standard queues, delay and dead-letter queues**; FIFO later (§9). Or FIFO in v1 |
| Q4 | Names | **Ids `que-` and `qak-`, API `/api/v1/sqs`, console "Queues"** (as `/eks`, `/rds` and `/s3` name the AWS service) |
| Q5 | Default | **Off while it is a preview**, on once M10.7 passes, as Spark did |
| Q6 | New dependencies (AGENTS.md: ask first) | `github.com/nats-io/nats-server/v2` and `github.com/nats-io/nats.go`, which bring `jwt`, `nkeys` and `nuid`; all pure Go |
| Q7 | Who can reach the listener? | **Every VPC, through its gateway; the LAN only if the operator opens the port.** Or bind to the VPC gateways alone, which nats-server's single listen address makes harder |
