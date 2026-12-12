# Genesis migration rollout

Draft. Part 1 is the shape of the thing. Part 2 is what to do, in order. Part 3
is why, cited to code — the steps stay terse and point here.

---

# 1. Overview

Move the network from `audius-mainnet-alpha-beta` to `audius-mainnet-beta`.

**The point is to put the history on chain.** `audius-mainnet-alpha-beta` does
not contain most of the network's history: the chain began part-way through the
protocol's life, and everything before it — the majority of users, tracks,
playlists, follows, saves, reposts and plays — exists only in the application
database. The chain holds what happened since. Anyone reconstructing state from
`audius-mainnet-alpha-beta` alone gets a fraction of it.

So the new chain cannot be synced from the old one; syncing would carry the same
gap forward. Instead `genesis-writer` reads a production snapshot and writes that
history directly into CometBFT blocks as synthetic transactions, producing a
chain that already contains it at height ~5,839 before it has ever run
consensus. Two nodes stand that chain up. The rest of the fleet joins in batches.
Then writes and indexing cut over, and the old chain is retired.

That is also why verification is the bulk of step 1: the artifact is the history,
and once it ships there is no second source to reconcile against.

Four things make it awkward, and most of the runbook exists because of them.

**Genesis is compiled into the binary** (`//go:embed prod.json`), so switching
chains needs a release, and publishing that release *is* the migration. The
build lives on a branch that must never merge.

**The fleet cannot move at once.** A validator that leaves keeps its voting
power until the old chain jails it, roughly 4.5 hours later. Past one third of
power departed-but-unjailed, the old chain halts — and a halted chain cannot
process the jailing transactions that would revive it. So nodes move ~10 at a
time, and the old chain is deliberately abandoned only at the end.

**Writes keep landing on the old chain until the end.** The relay, the API's
own write endpoints, DDEX, and every node recording plays all write to the old
chain while the fleet moves. The mirror (`openaudio mirror`, step 11) reads the
old chain's blocks and replays every `ManageEntity` and play transaction onto
the new chain, in block order, exactly once. So the new chain stays a complete
copy without touching any write path. Plays recorded *natively* on the new
chain, by migrated nodes serving audio, are the exception: nothing indexes
them until the indexer moves, so step 5 routes plays to nodes that stay put
until then.

**The indexer can only read one chain.** It has to stop on the old chain at a
known height and resume on the new one at a known height, with nothing lost or
counted twice in between. Step 12 is that handoff.

## Reversibility

Steps 1–13 are reversible, at costs from restarting a container to re-syncing a
node. **Step 14 is the point of no return** — after it the old chain is missing
writes. Step 15 retires the rollback anchors. Step 16 is cleanup. Step 17 is
cleanup the migration unblocks, and must wait for step 15.

## Contents

| | Step | |
|---|---|---|
| **A** | [1. Generate the genesis artifacts](#1-generate-the-genesis-artifacts) | |
| | [2. Register the second state-sync RPC](#2-register-the-second-state-sync-rpc) | |
| | [3. Build the new-network binary](#3-build-the-new-network-binary) | do not merge |
| **B** | [4. Run the bootstrap node](#4-run-the-bootstrap-node) | |
| | [5. Route plays through old-chain hosts](#5-route-plays-through-old-chain-hosts) | |
| | [6. Swap the bootstrap into place](#6-swap-the-bootstrap-into-place) | |
| | [7. Stand up the second snapshot RPC](#7-stand-up-the-second-snapshot-rpc) | |
| | [8. Confirm blocks](#8-confirm-blocks) | |
| | [9. Confirm snapshots](#9-confirm-snapshots) | |
| **C** | [10. Migrate the fleet](#10-migrate-the-fleet) | ≤10 per cycle |
| | [11. Start the mirror](#11-start-the-mirror) | |
| | [12. Switch the indexer](#12-switch-the-indexer) | |
| | [13. Revert play routing](#13-revert-play-routing) | |
| | [14. Stop relaying to the old chain](#14-stop-relaying-to-the-old-chain) | **irreversible** |
| | [15. Roll the fleet to `:stable`](#15-roll-the-fleet-to-stable) | **irreversible** |
| | [16. Retire the temporary RPC](#16-retire-the-temporary-rpc) | |
| **D** | [17. Follow-ons](#17-follow-ons) | after 15 |

**Appendix**

| | |
|---|---|
| [A. Source snapshot and writer inputs](#a-source-snapshot-and-writer-inputs) | step 1 |
| [B. The artifact: `chain.dump` and `MANIFEST.json`](#b-the-artifact-chaindump-and-manifestjson) | steps 1, 4 |
| [C. Verifying: replay, parity, calibration](#c-verifying-replay-parity-calibration) | step 1 |
| [D. Expected parity divergences](#d-expected-parity-divergences) | step 1 |
| [E. Node identity and the peer lists](#e-node-identity-and-the-peer-lists) | steps 3, 4 |
| [F. Snapshot interval and retention](#f-snapshot-interval-and-retention) | step 4 |
| [G. Why plays need routing](#g-why-plays-need-routing) | steps 5, 13 |
| [H. Fleet migration arithmetic](#h-fleet-migration-arithmetic) | step 10 |
| [I. The indexer boundary](#i-the-indexer-boundary) | step 12 |
| [J. Deeper reference](#j-deeper-reference) | all |

## Merge these first

| PR | Without it |
|---|---|
| [api#1028](https://github.com/AudiusProject/api/pull/1028) | step 12 cannot be executed at all |
| [api#1029](https://github.com/AudiusProject/api/pull/1029) | plays split across both chains for the whole migration |
| [#551](https://github.com/OpenAudio/go-openaudio/pull/551) | every node that state syncs loses its mediorum tables |
| [#572](https://github.com/OpenAudio/go-openaudio/pull/572) | the new chain runs with no upgrade schedule — no signer enforcement, no track-cid authorization, and mediorum never attests; #553 must be rebased onto it before the step 3 build |
| [#577](https://github.com/OpenAudio/go-openaudio/pull/577) | the mirror halts at the first post-snapshot track create, whose cids nobody attested (step 11) |
| [#605](https://github.com/OpenAudio/go-openaudio/pull/605), [#608](https://github.com/OpenAudio/go-openaudio/pull/608) | there is no mirror, and no way to pass over a refused write after investigating it (step 11) |
| [#610](https://github.com/OpenAudio/go-openaudio/pull/610) | the mirror halts on every post-snapshot track whose audio another account already claims, e.g. re-uploads of the same file (step 11) |
| [#553](https://github.com/OpenAudio/go-openaudio/pull/553) | **not merged** — it is the binary for steps 4–10; run `openaudio/go-openaudio:mainnet-beta`, which points at the image CI builds from it |

---
# 2. Rollout steps

## Phase A — build the shippable chain

### 1. Generate the genesis artifacts

1. Restore a production snapshot → [Appendix A](#a-source-snapshot-and-writer-inputs).
2. Run `genesis-writer` with `--priv-validator-key-file` pointing at the
   bootstrap validator key. Inputs and preconditions → [Appendix A](#a-source-snapshot-and-writer-inputs).
3. The run ends by writing `<data-dir>/chain.dump` and `<data-dir>/MANIFEST.json`.
   **Those are the artifact** — serve and ship from them, never from the
   writer's live database → [Appendix B](#b-the-artifact-chaindump-and-manifestjson).
4. Verify: `pg_restore` the dump into a scratch database, serve it from a node,
   replay into a scratch ETL database, then run parity against the source
   snapshot → [Appendix C](#c-verifying-replay-parity-calibration).
5. Judge the parity output against the known divergences → [Appendix D](#d-expected-parity-divergences).

### 2. Register the second state-sync RPC

The new network needs two state-sync RPCs, and `creatornode.audius.co` and
`v.monophonic.digital` must stay on the old chain as rollback anchors.

1. Register a new validator on L1 — `v.audius.rickyrombo.com` (endpoint TBD).
   This needs a real service-provider registration with stake, so start it early.

### 3. Build the new-network binary

**Do not merge.** Merging and shipping as `stable` *is* the migration. [#553](https://github.com/OpenAudio/go-openaudio/pull/553) is
this branch. Nodes run **`openaudio/go-openaudio:mainnet-beta`**, which points
at the image CI publishes from it:

- CI tags a PR's image with the SHA of GitHub's **merge ref**
  (`refs/pull/553/merge`), not the branch head. Find it in the CI run's
  `merge-manifests` job log.
- Retag by hand after every #553 rebuild you want nodes on:
  `docker buildx imagetools create -t openaudio/go-openaudio:mainnet-beta openaudio/go-openaudio:<merge-sha>`.
  Then check the digest matches what the bootstrap runs
  (`docker inspect validator` on the host). Never point `:edge` or `:stable`
  at it. CI only moves `:edge` on pushes to `main`, and `:stable` only from
  `v*` release tags, so a #553 build can't reach either by itself.
- The build reports version `2.0.0` (`pkg/version/.version.json`, set on the
  branch only) → step 15 for what that means at merge.

1. `pkg/core/config/genesis/prod.json` ← the new genesis file.
2. `ProdPersistentPeers` ← the bootstrap nodes → [Appendix E](#e-node-identity-and-the-peer-lists).
3. `ProdStateSyncRpcs` ← the same two hosts.
4. `pkg/core/config/upgrades.go` has an `audius-mainnet-beta` entry with both
   `AuthEnforcementHeight` and `ContentAuthEnforcementHeight` at 1. That entry
   comes from [#572](https://github.com/OpenAudio/go-openaudio/pull/572) on `main`; **rebase #553 onto `main` after #572 and
   [#577](https://github.com/OpenAudio/go-openaudio/pull/577) merge** and check the file before building. The schedule is compiled in like the
   genesis and keyed on its chain ID, so a build without the entry runs the
   new chain with no enforcement and mediorum never attests, silently.

Why both heights, and why block 1: track-cid authorization ([#477](https://github.com/OpenAudio/go-openaudio/pull/477), [#476](https://github.com/OpenAudio/go-openaudio/pull/476))
makes possession the entitlement — `core_auth_cids` records which user may
assert a cid — and it is checked inside the signer check, so it needs both
gates. It could never be enforced on `audius-mainnet-alpha-beta`, whose tracks
predate the projection; the genesis replay seeds a claim for every migrated
track's cids, which is what makes this chain the activation point, and
activating later would leave every track uploaded in between with unclaimed
cids. Mediorum attests exactly on chains whose embedded genesis has the gate,
so nothing else needs flipping. Coverage of the seeding is verified in
[Appendix C](#c-verifying-replay-parity-calibration).

## Phase B — stand up the new network

### 4. Run the bootstrap node

Same delegate key as `audius.rickyrombo.com`, different chain directory and a
fresh database.

1. Preseed the core files: copy `core/<chain-id>/` from the writer output,
   **minus every path in `MANIFEST.json`'s `exclude_from_bootstrap`** —
   `node_key.json`, `priv_validator_key.json`, `addrbook.json`,
   `priv_validator_state.json` → [Appendix E](#e-node-identity-and-the-peer-lists).
   Check `sha256sum config/genesis.json` against the manifest's `genesis_sha256`.
2. Preseed the database, **before the node's first start**:
   1. Copy `chain.dump/` to the host and create a new database on the node's
      Postgres. Restore with the node's bundled `pg_restore` (Postgres 15);
      the manifest's `dump.restore_min_pg_major` is the oldest that reads it.

      ```
      createdb -U postgres openaudio_beta
      pg_restore -U postgres -d openaudio_beta --no-owner --no-privileges \
        --jobs 8 --exit-on-error chain.dump
      ```
   2. Restore the mediorum tables from the old node's database into the same
      database: `uploads`, `audio_previews`, `qm_audio_analyses`,
      `blob_presence`, `blob_presence_state`. The chain dump holds none of
      them, and without them the node regenerates previews and analyses and
      re-walks the bucket.

      ```
      pg_dump -U postgres -d <old-db> -Fc -f mediorum.dump \
        -t uploads -t audio_previews -t qm_audio_analyses \
        -t blob_presence -t blob_presence_state
      pg_restore -U postgres -d openaudio_beta --no-owner --no-privileges mediorum.dump
      ```
   3. Point the node at it: `POSTGRES_DB=openaudio_beta` (or a full
      `OPENAUDIO_DB_URL`).
3. Point its storage at the existing node's, so both hold all blobs.
4. Environment:
   - `OPENAUDIO_ARCHIVE=true`
   - `OPENAUDIO_STATE_SYNC_SERVE_SNAPSHOTS=true`
   - `OPENAUDIO_STATE_SYNC_ENABLE=false` — it is the source, not a consumer
   - `OPENAUDIO_PERSISTENT_PEERS=` — empty; the second node does not exist yet
   - `BlockInterval=20000`, `Keep=2` → [Appendix F](#f-snapshot-interval-and-retention)
5. Confirm ≥80 GiB free, or snapshots silently skip.

### 5. Route plays through old-chain hosts

Set `playRoutingHosts` ([api#1029](https://github.com/AudiusProject/api/pull/1029)) to `creatornode.audius.co` and
`v.monophonic.digital`. Must be in place **before** any node migrates.

Why this is necessary → [Appendix G](#g-why-plays-need-routing).

### 6. Swap the bootstrap into place

1. Point the Caddy proxy for `audius.rickyrombo.com` at the new container.
2. Bring down the old node.
3. Bring up the new one, peering port open.

### 7. Stand up the second snapshot RPC

`v.audius.rickyrombo.com`, same artifacts and environment as step 4, except its
own delegate wallet. The same `exclude_from_bootstrap` paths stay behind; skip
the mediorum restore, since storage is off here.

1. Disable storage: no mediorum churn, and storage proofs are irrelevant for it.
2. Confirm ≥80 GiB free.

### 8. Confirm blocks

The node should produce the block after the writer's end height —
`first_live_height` in the run's `MANIFEST.json` (`end_height` + 1). **Do not
hardcode it here**, every run ends somewhere different.

If it does not, the validator key does not match genesis. That is the dead-chain
failure mode and it looks like "waiting for comet to catch up" at height 0.

### 9. Confirm snapshots

Check `ListSnapshots` or the `Snapshot created` log line. Do not assume — below
the first interval boundary the catch-up path yields nothing.

## Phase C — cut over

### 10. Migrate the fleet

Operators set the image tag to `:mainnet-beta` (step 3).

1. Friendlies with small fleets first.
2. **At most 10 at a time**, then wait for them to be jailed on the old chain
   before the next batch → [Appendix H](#h-fleet-migration-arithmetic).
3. **Do not** migrate the old network's snapshot RPCs — they are the rollback
   plan.
4. Ideally make one migrated node a state-sync RPC so the load is not on one
   machine.

Land [#551](https://github.com/OpenAudio/go-openaudio/pull/551) before this step, or every node that state syncs loses its mediorum
tables and the fleet regenerates previews and analyses at once.

**On the first migrated node, before the second batch**, confirm enforcement is
live. These are chain-level checks and need no indexer; a schedule mistake
makes every audio upload on a migrated node fail at transcode completion, and
this is the earliest point it can be seen.

1. An audio upload through the node reaches `done` and the node logs
   `attested upload cids`; a track create naming the resulting cids lands.
2. A track create naming another user's `track_cid`, submitted through the
   same API path, is refused with `manage entity rejected: track_cid ... was
   not uploaded for user`. The refusal is the API error response from
   `SendTransaction`; it is not logged, and a transaction pushed straight into
   the CometBFT RPC is never built into a block either way, so that is not a
   test.
3. An edit to a **migrated** track from the app lands. The app resends every
   cid field on an edit, so this passes because the replay seeded claims for
   those cids — a failure here means seeding, not the presence rule.

If uploads on a migrated node fail at transcode completion with `could not send
content attestation ...: tx waiting timeout`, the attestation is being dropped
by proposers whose image predates the schedule entry (they log `invalid tx made
it into prepare`). That is image skew across the fleet: check which sha the
proposing nodes run.

### 11. Start the mirror

Requires [#605](https://github.com/OpenAudio/go-openaudio/pull/605), [#608](https://github.com/OpenAudio/go-openaudio/pull/608) and [#610](https://github.com/OpenAudio/go-openaudio/pull/610) in the mirror's image. The
mirror is a subcommand of the `openaudio` binary. Run it in its own container
beside a new-chain node, not inside one:

```bash
docker run -d --name mirror -v /path/to/mirror:/data/mirror \
  -v /path/to/attest.key:/data/attest.key:ro <image> mirror \
  -source https://creatornode.audius.co \
  -target https://audius.rickyrombo.com,https://v.audius.rickyrombo.com \
  -start-height <new_chain_flush_from_block from MANIFEST.json> \
  -attest-key-file /data/attest.key
```

- **`-source`** is an old-chain node that serves `/core/crpc`, i.e. a state-sync
  RPC. The mirror reads blocks through CometBFT's `block` call because core's
  `GetBlock` re-sorts transactions.
- **`-target`** lists the new-chain validators to forward to; the first answers
  status and lookups. Each gets every transaction in the same order.
  `ForwardTransaction` does not relay to other validators, so a validator the
  mirror skips proposes empty blocks and the mirror waits through them. Every
  `-discover-interval` (default 1m) the mirror reads the first target's
  `/core/nodes` and forwards to any registered validator not listed, best
  effort: it neither waits for those nor halts on their errors.
- **`-start-height`** is `new_chain_flush_from_block` in `MANIFEST.json`:
  `source_last_indexed_block` + 1, the first old-chain block the snapshot does
  not contain. (The field keeps its flusher-era name.) It is used only on the
  first run; after that the cursor in `/data/mirror/cursor.json` decides.
- **`-attest-key-file`** holds a registered node's delegate key, hex, mode
  `600`. See "Refused writes" below. Never pass the key itself as a flag.

What it does: it follows the old chain **block by block**, and every
transaction from one old block commits before the next is read. A from-genesis
indexer of the new chain then sees the old chain's grouping: the ETL re-sorts
within a block and keys some rows on block number or time. It mirrors only
`ManageEntity` and plays; everything else on the old chain is per-node. It
advances its cursor only past committed transactions, and checks whether each
hash is already committed before sending it, so plays are never sent twice
across restarts.

**Watch `GET :8091/status`.**
- `cursor`: the next old-chain position. Everything before it is on the new
  chain.
- `halted`, `halt_reason`, `halt_hint`.
- `split_blocks`: old blocks whose transactions landed in more than one new
  block. Rare and benign: a proposal started part-way through a submission.
- `attested`, `skipped`.
- `lag_blocks` is only as fresh as the mirror's last read of the old chain's
  tip. While catching up, compare `cursor` with the source's own height.

**Refused writes halt the mirror, by design.** A write the old chain accepted
and the new one refuses may matter, and carrying on past it would replay later
writes onto a state the old chain never had. Investigate each one, then:

- **Track audio claimed by another account** (`orig_file_cid ... was not
  uploaded for user N`). An upload made to the old chain after the snapshot was
  attested by no node, so a re-upload of a file someone else already claims is
  refused. With `-attest-key-file` the mirror handles this itself. It looks up
  the track's own upload (`GET /uploads/<audio_upload_id>` on the source), and
  if that upload holds the same `orig_file_cid` it attests the upload's cids
  for the track's user. Then it waits for the next block, so every validator
  has the claim, and retries. This is what a new-chain storage node does on
  upload, so it grants nothing a live upload would not. Spam re-uploads go
  through too, which matches the old indexer.
- **A write the old indexer also rejected.** Confirm the live API shows the
  state the *earlier* write left, then restart with `-skip-tx <hash>` and
  record it. The old chain committed it, but nothing indexed it. Seen so far:
  - a client reusing a track id (`Track N already exists`): the API shows
    that id as the first track, and the second doesn't exist;
  - a new account taking a handle someone else holds (`handle "x" already
    exists`; handles are case-insensitive): the API has no such user id and
    nothing for its wallet.
- **Anything else** stays halted until someone decides.

Keep a log of every skip: hash, user, and the evidence. Old-chain duplicate
commits (gossip re-admission) need nothing: the mirror sends each hash once.

**Throughput.** Catching up runs at about 2.3–2.4 old blocks/s against the old
chain's ~0.75, so the backlog shrinks by about 1.6 blocks/s. A week-old
snapshot (~400k blocks) takes roughly 2.5–3 days to reach the tip. Start the
mirror as soon as the bootstrap pair is up (step 8), long before the indexer
switch needs it at the tip.

`ContentAuthStrictHeight` must stay unset while the mirror runs. Mirrored
track creates that name unclaimed cids rely on the first assertion taking the
claim ([#577](https://github.com/OpenAudio/go-openaudio/pull/577)).

### 12. Switch the indexer

After the switch, confirm that the decoy create from step 10's check 2 never
appears in the ETL.

Requires [api#1028](https://github.com/AudiusProject/api/pull/1028) — it provides `etlStartingBlockHeight` and
`etlEndingBlockHeight`.

The switch is a zero-downtime handover. The API keeps serving from its database
throughout, and nothing is indexed twice or skipped.

1. **Get the mirror to the tip.** Not halted, and its cursor within a block or
   two of the old chain's height. Switch early in the fleet migration: plays
   recorded natively on the new chain before the switch are never indexed.
2. **Pick `X` a little ahead of the old indexer**, far enough that the config
   rollout lands first, and set `etlEndingBlockHeight=X`. Confirm it took
   effect while the indexer is still below `X`.
3. **Once the old indexer has stopped at `X` and the mirror's `cursor` is past
   `X`, find `H` from the chain, not the clock.** Take the last mirrored
   transaction at or below old block `X` (`ManageEntity` or plays; walk back
   from `X` if `X` itself has none), and look up its hash on the new chain
   (`GetTransaction`). `H` is the new block it landed in. There is no race:
   the mirror does not read old block `X + 1` until everything from `X` has
   committed, so nothing from after `X` can be at or below `H`.
4. **Start the new indexer at `H + 1`** (`etlStartingBlockHeight`).
5. **Clear both indexer bounds.** They are one-shot and nothing consumes them.
6. Leave the mirror running. Old writes above `X`, from un-migrated nodes and
   the relay until step 14, land above `H` and are indexed from the new chain.

Boundary reasoning → [Appendix I](#i-the-indexer-boundary).

### 13. Revert play routing

Clear `playRoutingHosts` any time **after** step 12. Plays recorded on the old
chain from then on reach the new chain through the mirror and are indexed
above `H`, and plays recorded on migrated nodes are indexed natively. Neither
side loses or duplicates them → [Appendix G](#g-why-plays-need-routing).

### 14. Stop relaying to the old chain

**Irreversible.** After this the old chain is missing writes.

1. Switch writes only **while the mirror is at the tip and not halted**.
   Otherwise a user's create can still be waiting in the mirror while their
   next update goes straight to the new chain and is refused.
2. Roll out the change that makes the new chain the API's write target, for
   the relay and the v1 write endpoints alike.
3. Keep the mirror running. Un-migrated nodes still record plays on the old
   chain, and the mirror carries them over.

### 15. Roll the fleet to `:stable`

**Irreversible.** This retires the old-chain rollback anchors. Everything
remaining moves, including the old network's snapshot RPCs.

This is where #553 finally merges, and its release becomes `:stable`.

1. Squash-merge #553. In the squash title, remove "— *DO NOT MERGE*" but keep
   the `!` (`build(core)!: ...`).
2. Release-please then opens "chore: release 2.0.0". It takes the current
   version from `.release-please-manifest.json` (`1.x`), not from
   `.version.json` (already `2.0.0` on the branch), and the `!` makes the next
   version a major one. **Don't hand-edit the manifest to 2.0.0 first**: the
   `!` would then make it 3.0.0.
3. Merging the release PR tags `v2.0.0`, which moves `:stable`.

Past this point the old chain has fewer than 30 active validators, jailing has
stopped, and it will halt — by design → [Appendix H](#h-fleet-migration-arithmetic).

Once the old chain stops producing blocks, the mirror finds nothing new. Check
that its cursor has reached the old chain's last block, then stop it and keep
its cursor and skip log with the migration records.

### 16. Retire the temporary RPC

1. Ship a change naming another node as a state-sync RPC in place of
   `v.audius.rickyrombo.com` — ideally `creatornode.audius.co` or
   `v.monophonic.digital`, now that they have moved. CometBFT refuses to state
   sync from fewer than two, so this must ship **before** the deregistration.
2. Deregister `v.audius.rickyrombo.com`.

## Phase D — follow-ons

### 17. Follow-ons

**Remove the legacy reward wire-compat layer.**
[#232](https://github.com/OpenAudio/go-openaudio/pull/232) deletes the pre-pool `LegacyRewardMessage` decode path,
the sha256 legacy signing scheme, and the `launchpad_authority_rm` table, all
of which exist only to replay `audius-mainnet-alpha-beta`'s historical reward
bytes at block-sync time. `audius-mainnet-beta` was written from table state
and carries only pool-shaped reward transactions, so on it the layer is dead
code. It is not dead on the old chain: any node still block-syncing there needs
it, and `main` ships to the old chain as `:stable` until step 15. Merge once
every node has moved, and not before. It is deliberately absent from the
"merge these first" table.

---
# 3. Appendix

## A. Source snapshot and writer inputs

**Getting a source snapshot first.** The writer reads a restored production
database, and the routine backup is not directly restorable: the
`db-backup` job in audius-k8s builds its `pg_dump` from a `--table` allowlist,
which omits types and functions, so the restore fails on missing types rather
than on anything obvious. Take the dump with `--exclude-table-data` instead, so
the schema comes across whole and only the bulk rows are skipped. Verify this
against the current job before relying on it.

`user_balance_history` is roughly 85 GB of a ~276 GB snapshot and the migration
never reads it. Excluding its data cuts the restore substantially. Confirm
nothing you need has started reading it before dropping it.

The source DSN and the validator key are not sufficient inputs. `rewards` is the
writer's **first** step, so anything missing fails the run in its first second
rather than hours in:

- `--core-dsn` → the **old core chain** Postgres. Reward pools and rewards are
  rebuilt from `core_reward_pools` / `core_rewards`. Read-only and safe against a
  running node, but it must stay reachable for the whole run — over a
  port-forward, that means the forward stays up.
- `LAUNCHPAD_OLD_SECRET` and `LAUNCHPAD_NEW_SECRET` in the environment — env
  only, never flags, since a flag reaches `argv`.
- `--launchpad-mints` → the mint address file. Every launchpad key is a function
  of `(secret, mint)`; the secrets alone derive nothing.
- The destination database must already **exist**. `--run-migrations` applies the
  schema but does not create the database.
- The destination must be empty in **both** halves: an empty Postgres database
  *and* no leftover CometBFT `core/` directory. A stale blockstore panics the
  writer immediately with `BlockStore can only save contiguous blocks`.

The validator set is hashed into every block header, so the key cannot be swapped
afterwards — a different key means rebuilding the chain. Whoever runs the writer
must hold the bootstrap's delegate key at write time.

## B. The artifact: `chain.dump` and `MANIFEST.json`

A successful run leaves:

```
<data-dir>/
  core/<chain-id>/   CometBFT home: genesis, blockstore, state
  chain.dump/        pg_dump --format=directory of the chain database
  MANIFEST.json      chain_id, end_height, first_live_height,
                     source_last_indexed_block, new_chain_flush_from_block,
                     genesis_sha256, genesis_validator_address,
                     dump.{pg_dump_version, server_major, restore_min_pg_major},
                     writer_commit, exclude_from_bootstrap
  postgres/          the writer's managed cluster (only without --dst-dsn)
```

`MANIFEST.json` replaces the hand-written `BUILT_FROM.txt`: read heights, hashes
and the mirror's start height (`new_chain_flush_from_block`) from it instead
of from log lines.

**Why a dump, not the live database.** The verification node, the ETL, and every
other service take the chain DB as `OPENAUDIO_DB_URL`, and any of them can
destroy it. A node whose binary does not embed *this* artifact's genesis does
not fail -- it takes its "generate a new genesis" path and runs the core
migrations **down**, dropping every table the writer just filled.
`OPENAUDIO_ENV=dev` loads the embedded `dev.json`, so a binary built before the
genesis was copied in looks completely normal until it wipes the write. This
happened on 2026-08-25 and cost a 3h36m write. The writer now dumps before it
exits, so the dump predates anything else connecting, and every consumer
restores its own copy:

```
createdb <name>
pg_restore -d <name> --no-owner --no-privileges --jobs 8 --exit-on-error <data-dir>/chain.dump
```

A wiped copy costs a re-restore, not a re-run. `--no-dump` skips the dump; the
manifest is still written with `"dump": null`.

**Version pinning.** `pg_restore` cannot read an archive from a newer
`pg_dump`, and `pg_dump` cannot dump a newer server, so server ≤ `pg_dump` ≤
node. The node image bundles Postgres 15. `--target-pg-major` (default 15)
therefore:

- pins the managed cluster to exactly that major, rather than whatever is
  newest on the machine (a Homebrew `postgresql@15` on macOS);
- refuses a `--dst-dsn` server newer than it before writing anything
  (`--allow-newer-postgres` overrides, loudly, for output you will move some
  other way);
- picks a `pg_dump` in range, and fails up front if there is none.

The 2026-08-25 artifact predates this: it sits in a PG17 cluster on macOS, so
no PG15 tool can dump it and no PG15 `pg_restore` can read a PG17 dump. Moving it
took a manual `pg_dump` → `rsync` → `pg_restore`; that is still the procedure
for that artifact.

**Sealing is now optional.** If you serve from the writer's live database
anyway — a `--no-dump` run, or the 2026-08-25 artifact — seal it first so
nothing can connect to the original:

```sql
ALTER DATABASE <artifact> WITH ALLOW_CONNECTIONS false;
CREATE DATABASE <artifact>_serve TEMPLATE <artifact>;
```

A sealed database still works as a `TEMPLATE` -- that is how `template0`
works -- and the copy is file-level (minutes, not a re-run).

Either way, verify **after** the services are up: a count taken before you
start a node certifies a state the node may then change.

## C. Verifying: replay, parity, calibration

**Running the verification.** Serve the artifact from a node, replay it into a
scratch ETL database, then compare that against the source snapshot. Serve
from a database **restored from `chain.dump`** (or the serve copy of a sealed
database, [Appendix B](#b-the-artifact-chaindump-and-manifestjson)), and point `--db` at an
ETL database, never the chain database -- the replay creates ETL schema and
drops serving indexes in whatever it is given.

```
cmd/genesis-writer/replay/replay.sh run \
  --rpc http://localhost:50051 \
  --db  postgres://.../etl_<name> \
  --end <writer end height> \
  --restart-cmd '<how to restart postgres>'

cd pkg/etl && go run ./parity \
  --db      postgres://.../etl_<name> \
  --prod-db postgres://.../<source snapshot>
```

**Consensus auth state.** Parity compares the ETL to the source and never reads
the `core_auth_*` tables, which the writer projects through a separate code
path. Check them against the same snapshot, on the serve copy:

```
go run ./cmd/genesis-writer verify-auth \
  --src-dsn postgres://.../<source snapshot> \
  --dst-dsn postgres://.../<serve copy>
```

It compares every row, column by column: users (wallet, handle,
deactivation), grants (approval, revocation), developer apps (owner,
deletion), track and playlist ownership and deletion, and the seeded cid
claims. It must print `ok` for every table. The projection skips rows it cannot
attribute rather than failing, so a partial or wrong seed replays clean and only
shows up once enforcement is live.

`replay.sh run` is idempotent and resumes, so a failure part-way can just be
re-run. It ends by restoring settings, recreating the serving indexes it
dropped, and vacuuming; parity needs that to have finished.

**Calibration, from the 2026-08-25 verification run** (`/Volumes/T7 Shield/
genesis-writer-test-6-30/run-2026-08-25`, against a 276 GB prod snapshot):
writer 3h47m producing 5,839 blocks and 58,235,010 transactions; replay 10h00m
indexing 56,817,444 manage-entity rows and 28,341,822 plays with 206 rejections;
parity ~4 minutes over 410,043 sampled rows. Two runs from the same snapshot
produced identical counts, so a deviation is signal. Use these to sanity-check
a run in progress, not as expected values -- a fresh snapshot changes all of
them.

*The source DSN and the validator key are not sufficient inputs.* `rewards` is
the writer's **first** step, so anything missing here fails the run in its
first second rather than hours in:

- `--core-dsn` -> the **old core chain** Postgres. Reward pools and rewards are
  rebuilt from `core_reward_pools` / `core_rewards`. Read-only, safe against a
  running node, but it must be reachable for the whole run -- over a
  port-forward, that means the forward stays up.
- `LAUNCHPAD_OLD_SECRET` and `LAUNCHPAD_NEW_SECRET` in the environment -- env
  only, never flags, since a flag reaches `argv`.
- `--launchpad-mints` -> the mint address file. Every launchpad key is a
  function of `(secret, mint)`; the secrets alone derive nothing.
- The destination database must already **exist**. `--run-migrations` applies
  the schema but does not create the database.
- The destination must be empty in **both** halves: an empty Postgres database
  *and* no leftover CometBFT `core/` directory. A stale blockstore panics the
  writer immediately with `BlockStore can only save contiguous blocks`.

Budget the runtime from a measured run rather than this document, and re-derive
it before it is used to size the cutover window.

## D. Expected parity divergences

**Parity does not come back clean, and it is not supposed to.** Treat these as
expected and investigate only what is *not* on this list:

| Divergence | Why it is expected |
|---|---|
| `playlists.metadata_multihash` | chain provenance the migration legitimately rewrites |
| `track_price_history`, `album_price_history` | derived from current metadata, so history collapses to one row per entity. Harmless in production: the API keeps its own database and skips to the tip (Reference SS2), so it never reads these from a from-genesis replay |
| `in_playlists_entries` | the source holds duplicate array entries; the ETL total equals the source **distinct** count |
| `playlists_previously_containing_track` | the migration is *more* complete than the source |
| `stems`, `remixes` | ditto -- it recovers relationships the legacy Python indexer never wrote, derived from each track's own `stem_of` / `remix_of` |

The last three are cases where the reference is the less accurate side. A
review that assumes "source is truth" will flag the migration for being right.

Row-level mismatches you will also see, all pre-existing ETL behaviour rather
than migration defects -- they would occur identically on live indexing:

| Mismatch | Cause |
|---|---|
| a handful of `tracks.genre`, e.g. `sn_SomeGenre` -> `Sn_somegenre` | `NormalizeGenre` re-cases on write, while `ValidateGenre` documents genre as free-form. The two disagree; the chain carries the original, so re-indexing fixes it |
| occasional `tracks.musical_key` -> NULL, e.g. `"G flat"` | the allowlist mirrors apps' `is_valid_musical_key` and drops anything outside it. The chain carries the value |
| `track_downloads` reports rows "missing" | not missing -- row counts match exactly. The migration disagrees on `parent_track_id` for downloads of tracks that have since been **deleted**: deletion clears `stem_of` and the `stems` row, so the ETL cannot recover the historical parent. Every consumer joins on the downloaded track and filters `is_delete = false`, so those rows are already excluded from both counts. Nothing reads them |

Every "missing" row in the report should reconcile to one of these or to the
stems/remixes and price-history entries above. On the 2026-08-25 run all 2,980
did. An unexplained one is worth stopping for.

## E. Node identity and the peer lists

The node key **is** the comet key (`p2p.NodeKey{PrivKey: envConfig.CometKey}`,
`setup.go:105`), so a node's P2P id is its validator address. The bootstrap's
id is therefore its genesis validator address lowercased, derivable before it
ever runs. `v.audius.rickyrombo.com` cannot be listed until it exists; until
then the second node reaches the network by dialling the first and PEX
propagates. Fill it in before step 15.

The bootstrap must **not** inherit a `node_key.json` from the writer output. The
one left there belongs to whichever node last ran against that directory — on the
2026-08-25 artifact, the verification node — and seeding it gives the bootstrap a
P2P identity unrelated to its delegate key and unrelated to the id in
`ProdPersistentPeers`. Delete it and let the node derive its own.

The same holds for every per-node file a CometBFT home accumulates. The writer
lists them in `MANIFEST.json` under `exclude_from_bootstrap`, with whether each
existed when it finished:

| Path under `core/<chain-id>/` | Why it stays behind |
|---|---|
| `config/node_key.json` | P2P identity of whichever node last ran there |
| `config/priv_validator_key.json` | the node derives it from `OPENAUDIO_DELEGATE_PRIVATE_KEY`; it must match `genesis_validator_address` ([J §3](#3-the-two-keys--they-are-different-and-only-one-is-ephemeral)) |
| `config/addrbook.json` | peer book of whichever node last ran there |
| `data/priv_validator_state.json` | double-sign guard of whichever node last signed there |

Anything that ran against the output after the writer (a verification node)
can add files the manifest marks absent, so exclude every listed path, not just
the ones marked present.

`v.audius.rickyrombo.com` cannot be listed until it exists and its delegate key
is known. Until then the second node reaches the network by dialling the first,
and PEX propagates from there. Fill it in before step 15.

## F. Snapshot interval and retention

Set `BlockInterval` to 20,000 rather than the 100,000 default, keeping `Keep` at
2. At the default there is no snapshot until height 100,000 — the catch-up path
rounds down to the interval grid, which yields 0 below the first boundary — so
nothing can state sync onto the new chain for most of a day, which is also when
the fewest nodes are on it.

It is producer-side: the three uses are all in snapshot creation
(`state_sync.go`), and consumers discover snapshots through `ListSnapshots`, so
lowering it on the bootstrap needs no agreement from anyone else.

Do not lower it so far that snapshots rotate out from under a syncing node.
Retention is `Keep × BlockInterval`, and `pruneSnapshots` deletes by name order
with no regard for restores in flight. Size it against a measured restore time —
the allowlist is ~46 GB on the migrated chain, nearly all of it
`core_transactions`, and every state-syncing node receives all of it.

## G. Why plays need routing

Plays are recorded by whichever node **serves the audio**. `logTrackListen`
runs at the top of mediorum's `serveBlob`, before it 307s to storage. A
migrated node therefore writes its plays to the new chain while the indexer is
still reading the old one. The mirror carries old-chain plays forward, but
nothing carries new-chain plays back, so plays recorded natively on the new
chain before the indexer switch (below `H`) are never indexed. Over a multi-day
fleet migration that would be a large fraction of all plays.

Point the routing at nodes that stay on the old chain. `creatornode.audius.co`
and `v.monophonic.digital` are the natural choice: store-all, and held back as
rollback anchors anyway. Bandwidth is not a concern -- they 307 to presigned
storage rather than streaming bytes, so the cost is one request and a signature
per play. The original hosts stay behind them as fallbacks, because a freshly
uploaded track may not have replicated to a store-all node yet and must still
stream.

After the switch the routing no longer matters. Old-chain plays reach the new
chain through the mirror above `H`, and new-chain plays are indexed where they
land, so step 13 can revert it at leisure. What remains before the switch is
the fallback traffic, which keeps the number of native new-chain plays below
`H` small, and the reason to switch the indexer early in the fleet migration.

## H. Fleet migration arithmetic

**Why ten, and why wait.** Every registered node runs its own warden on a
60-minute ticker (`registry_bridge.go:104`), and each run jails at most one
validator, so fleet-wide throughput is high -- not the constraint. The
constraint is eligibility: a validator must propose **no blocks across 8 SLA
rollups**, and a rollup is 2048 blocks (~34 minutes at prod's 1s cadence), so
roughly **4.5 hours** of silence before it can be jailed at all. A batch
therefore clears in about five hours, not one. Departed-but-unjailed
validators keep their voting power the whole time, which is what the ⅓ ceiling
is measured against.

Attestations are not the binding constraint and can be ignored when sizing
batches: deregistration needs 5 signatures from a rendezvous of 15, which
survives until roughly ⅔ of the pool is unreachable -- twice the ⅓ at which
the chain has already halted.

Jailing stops once the old network is down to ~30 active validators: the
underperformance purge has a killswitch below that count, so nothing further
is ever jailed. From there, roughly ten more departures halt the old chain,
and a halted chain cannot commit the jailing transactions that would unhalt
it -- recovery means operators bringing nodes back. So the last stretch of the
fleet is a decision to let the old chain go, and belongs after step 14, not
inside this step.

## I. The indexer boundary

The old indexer covers old blocks up to `X`. The mirror puts old blocks after
`X` on the new chain above `H`, and the new indexer covers everything above
`H`. Each write is indexed exactly once.

That rests on the mirror's block-by-block rule. It does not read old block
`X + 1` until every transaction from `X` has committed, so the last of `X`'s
transactions lands in a strictly earlier new block than the first of
`X + 1`'s. Defining `H` as the new block holding the last mirrored transaction
at or below `X` therefore splits the two exactly. That is why step 12 derives
`H` from a transaction hash after the fact, instead of reading the new chain's
height at some moment: a height read while the mirror runs is either early
(writes from `X` land above `H` and are indexed twice) or late (writes from
`X + 1` land at or below `H` and are never indexed).

If a block is ever split (`split_blocks` on `/status`), that is fine: it
spreads one old block over several new ones, but never mixes two old blocks
in one new block, and `H` is the last of them.

Duplicates, if they happen anyway, are mostly harmless. A repeated
`ManageEntity` create is rejected as "already exists", and updates replayed in
order end in the same state. Plays have no unique key and count twice.

`X` must be in the future when it is set. Choosing one at or below the current
tip races the config rollout: the indexer sails past it.

Both indexer bounds are one-shot and nothing consumes them — the ETL re-reads
them on every startup. A start height left set makes each restart re-index from
it, and `etl_plays` has no unique key, so plays duplicate rather than upsert. An
end height left set stops the indexer at `X` forever. Both log at warn while in
effect.

## J. Deeper reference

### 1. Facts that shape the plan

| Fact | Where | Consequence |
|---|---|---|
| Genesis is compiled into the binary | `config/genesis/genesis.go` (`//go:embed prod.json`) | Switching chains **requires a release**. Binary ships before anything cuts over. |
| Chain ID changes: `audius-mainnet-alpha-beta` → `audius-mainnet-beta` | `genesis/prod.json:3` | Hard network split. CometBFT compares `NodeInfo.Network` at handshake, so old and new nodes **cannot** peer even when they dial each other. |
| Data dir is namespaced by chain ID | `config/setup.go:67` — `cometRootDir = RootDir/chainID` | New chain gets a **fresh directory**; old chain data is untouched. Rollback is "ship the old image". Cost: both chains on disk. |
| Prod **genesis** lists 9 validators @ power 10; new genesis lists 1 @ power 100 | `prod.json`, new `genesis.json` | One validator is 100% of voting power, so the bootstrap node commits blocks alone. See §3. |
| The **live** validator set is far larger than genesis — 67 of 72 registered nodes at the time of writing | `/core/nodes/verbose` on any node | Validators join by registration, not by genesis. Quorum and jailing math in the Runbook is over the live set, not the 9. Read the current number rather than assuming. |
| Two hardcoded peer lists | `config.go:55` (`ProdPersistentPeers`), `config.go:85` (`ProdStateSyncRpcs`) | Both point at old-network hosts. Both must change in the shipped image. |
| `ServeSnapshots` defaults **false** | `config.go:240` | Nobody serves snapshots unless explicitly enabled. |
| Snapshot interval defaults to 100,000 blocks | `config.go:243` | First snapshot at height 100,000. See §2. |
| Archive mode disables pruning | `data_companion.go` — `if s.config.Archive { return 0 }` | `OPENAUDIO_ARCHIVE=true` keeps full history. Only affects *future* pruning; it does not restore already-pruned blocks. |
| Mediorum presence is judged from the **bucket**, not the DB | `mediorum/server/repair.go:553-595` | A fresh mediorum DB does **not** trigger re-download. No blob egress from wiping it. |
| Empty blocks every 1s in prod | `setup.go:153` (`CreateEmptyBlocksInterval`; 200ms only on stage/dev) | Sets the clock for §2. |

### 2. State sync: what it carries, and when the first one appears

A snapshot is a chunked `pg_dump` (`state_sync.go:createSnapshot` →
`createPgDump`) restricted to a **33-table allowlist** of core consensus tables.
It contains no application tables and no `etl_*` tables.

**That is correct for this fleet.** No node runs the ETL today, and the API is
intended to skip to the tip — which lines up with where the old-chain indexer
left off. Nodes need consensus state, not the migrated application data, so the
allowlist needs no change and this is not a blocker.

#### Restoring a snapshot truncates the entire public schema

The data directory is namespaced by chain ID, but **Postgres is not**. There is
one `OPENAUDIO_DB_URL`, and both core (`config.go:260`) and mediorum
(`mediorum/mediorum.go:162`) read it, so every table lives in one `public`
schema shared by both chains.

Before loading a snapshot the restore runs, for **every** table in `public` —
not just the 33 it restores (`state_sync.go:881-898`):

    SELECT tablename FROM pg_tables WHERE schemaname='public'
    -- then TRUNCATE TABLE <each> CASCADE

So a node joining the new chain has its entire database cleared and then
repopulated with only the core consensus tables. Per table group:

| Tables | After state sync |
|---|---|
| `core_*` (the 33 in the allowlist) | wiped, restored from the snapshot — the intended outcome |
| `etl_*` and app tables | wiped, not restored — fine, nothing runs the ETL (§2) |
| mediorum `blobs` | wiped, rebuilt by re-listing the bucket. No blob re-download, but a full list cycle |
| mediorum `uploads` | wiped, refills over HTTP via `scrollUploadsFromPeers` (`upload_client.go:58`), cursor-tracked per peer. Independent of the chain, so it heals across the migration split |
| `audio_previews` | wiped, **recomputed from audio** — `findMissedJobs` → `generateAudioPreviewForUpload` once `uploads` is back |
| `qm_audio_analyses` | wiped, **recomputed on demand** (`serve_blob.go:732`) |
| `delist_statuses` + `delist_status_cursor` | both wiped together, so the poller re-fetches from the trusted notifier from zero and self-heals |

Nothing is permanently lost, but the last two are real CPU on every node that
joins — and in a fleet-wide migration they all pay it at once. Either have
operators dump and restore those tables across the switch, or land the scoping
fix so state sync stops truncating tables no snapshot restores
([#551](https://github.com/OpenAudio/go-openaudio/pull/551)), after which this row of the table becomes moot.

The delist behaviour is worth being precise about: it self-heals **only because
the cursor is truncated alongside the data** (`delist_statuses.go:175`). Were
the data cleared and the cursor kept, the poller would resume from the old
cursor and the gap would be permanent. Nothing needs carrying across by hand.

#### First snapshot arrives at height 100,000

`createSnapshot` only fires on `height % BlockInterval == 0`, and the catch-up
path computes `latestHeight - (latestHeight % blockInterval)`
(`state_sync.go:187`). The chain starts life at the writer's end height — a few
thousand blocks, not zero — so with the default
interval of 100,000 there is **no snapshot until the chain reaches 100,000** —
94,181 blocks away.

At the prod cadence of one empty block per second that is **~26 hours**, and
~37 hours if blocks average 1.4s. Roughly a day to a day and a half.

Letting it churn is the right call: it needs no config change, no code change,
and no deviation from how every other node is configured, and it buys a natural
soak window to prove out dual-writing before anyone else can join. The tradeoff
to accept knowingly: until that snapshot exists, any node joining the new chain
must block-sync all 5,818 migration blocks and re-execute them. So **do not
point other nodes at the new chain before height 100,000**.

If that window ever needs shortening, `OPENAUDIO_STATE_SYNC_BLOCK_INTERVAL`
lowers it — but see §7 for why not to set that on the old chain today.

### 3. The two keys — they are different, and only one is ephemeral

This distinction caused confusion; both keys are called "the signer" in
conversation.

#### Migration transaction signer — ephemeral by design, keep it that way

`genesis_migration_address` (`0x7D01Cd0A89cc73F5a6DBEd10992AA472A2312D5F`) is
written into genesis app_state alongside `genesis_migration_end_height` (5,818)
by `cmt_state.go:155`. It signs the migration `ManageEntity` transactions and is
locked out above that height.

Nothing in this analysis discourages making it ephemeral. Destroying it after
the write is good practice — genesis pins both the address and the height ceiling,
so a leaked key buys an attacker nothing.

#### CometBFT validator key — must survive the write

Separate key, different job. The writer loads `priv_validator_key.json`
(`cmt_state.go:45-47`) and signs a **real precommit vote over every block**
(`writer.go:790`), producing a `Commit` with one signature from that validator
(`writer.go:794-803`). Genesis lists that same key as the sole validator at
power 100, so the artifact is internally consistent and block-syncs verify.

The consequence: at height 5,818 the validator set is `{V}` with 100% voting
power, and validator set changes only happen through the app, which requires
blocks. **Whoever runs the bootstrap node must hold V's private key, or the
chain cannot produce its first live block and is dead on arrival.**

This is why the dev chain produced blocks fine: there the writer output *was*
the node's data dir, so the matching key was sitting right next to genesis. The
verification node on the T7 has a `priv_validator_key.json` whose address
(`16929B36…`) does not match its genesis validator (`2B500DE8…`), which is
exactly why it never produced a block and sat at height 0.

V can still be *ephemeral in the useful sense*: it produces blocks until real
validators register through the normal flow, then gets rotated out of the
validator set. It just cannot be destroyed at write time.

#### V is not free to choose — it is derived from the delegate key

`ensurePrivValidator` (`config/setup.go:231`) derives the CometBFT key from
`OPENAUDIO_DELEGATE_PRIVATE_KEY`:

- file missing → generated from the derived key
- present and matching → loaded
- present and **not** matching → regenerated, unless it has prior signing
  history (`LastSignState.Height > 0`), in which case the node refuses to start
  rather than risk a double-sign

So the genesis validator cannot be an arbitrary key kept in a vault. It must be
the key rickyrombo will derive from its own delegate key, or the node comes up
as a non-validator and the chain is dead. This also resolves the custody
question: the writer does not need a key handed to it out of band, it needs the
bootstrap node's delegate key.

Three files are easy to conflate:

| File | Purpose | Shared when seeding a second node? |
|---|---|---|
| `config/node_key.json` | P2P identity — the ID in `<id>@host:26656` | No — must be unique |
| `config/priv_validator_key.json` | ed25519 consensus key, signs precommits | No — derived per node |
| `data/priv_validator_state.json` | last signed height/round, double-sign guard | No |

A node whose validator key is not in genesis `validators[]` is simply a full
node: it follows and validates but never proposes or votes. That is the desired
state for every node except the bootstrap.

### 4. What the genesis writer needs to be shippable

Less than it might appear.

**No code change is strictly required.** `--priv-validator-key-file`
(`main.go:101`) already lets you point the writer at the real bootstrap node's
validator key, so genesis lists that node and it can produce blocks immediately.
The operational cost is that the writer machine temporarily holds that key.

**The bootstrap *peer* list is not a writer concern.** The writer produces the
*validator* set (genesis); the *peer* list is `ProdPersistentPeers` in
`config.go:55`. Two different lists in two different places — no writer change
needed for peers.

Optional, worth considering:

- **Refuse to run when genesis and the key disagree** — see below.

#### Why genesis has one validator, not nine like prod

Mirroring prod's shape (9 validators at power 10) produces a chain that cannot
commit a single block. Two independent CometBFT constraints:

1. **Signature slots must equal validator-set size.**
   `verifyBasicValsAndCommit` (`cometbft/types/validation.go`) rejects on
   `vals.Size() != len(commit.Signatures)`. The writer emits a **one-element**
   `Signatures` slice (`writer.go:798`), so with nine validators every block
   fails validation outright.
2. **The signer needs >2/3 of total voting power.**
   `votingPowerNeeded = TotalVotingPower * 2 / 3`. At 9 × power 10, one
   validator holds 11% — not enough to sign history, and not enough for the one
   node actually running to produce the first live block either. The chain halts at the
   migration boundary.

Hence one validator at power 100: 100% of voting power is the only shape where
a single signer can both write the history and continue the chain.

That power does not persist once the node runs. `core_registered_nodes` starts
empty on the new chain — the writer never seeds it — so the bootstrap node finds
itself absent and self-registers through the registry bridge, which is permitted
without peers precisely because it is in genesis (`registry_bridge.go:325`).
Registration carries `ValidatorVotingPower`, **10** on mainnet
(`config.go:90`), and registrations are rejected outright at any other value
(`registration.go:52`). So V is rewritten from 100 to 10 by its own
registration. Harmless while it is alone — it is still 100% of the set — and it
is in fact how the chain reaches the normal 10-per-validator shape as others
join. Worth knowing, because the "power 100" invariant above holds only until
the bootstrap node's first successful registration.

Pre-listing the other validators would require *both* giving bootstrap >2/3
(e.g. bootstrap 100, others 1 each → 91.7%) *and* changing the writer to pad
`Signatures` with `BlockIDFlagAbsent` entries. Not worth it: at power 1 the
others are decorative, so the validator-set rebalance still has to happen
through the app afterward. Add real validators post-launch via the normal
registration flow instead.

This does leave the bootstrap node a single point of failure until real
validators are registered and weighted — but that is true of any shape where
only one node is actually running, so it is not a cost of this choice.
#### Do not refuse to start when the key is absent from genesis

An earlier draft of this document suggested exactly that -- compare the
validator key against the genesis set at startup and refuse on a mismatch. It
would break the entire rollout.

New-chain genesis lists **one** validator. Every other node's key is
deliberately not in it; they join through registration (Runbook step 10), which
is the only mechanism by which the fleet ever reaches the new chain. A node that
refused to start because its key is absent from genesis would mean no node could
join at all.

The check that matters already exists and is a different one:
`ensurePrivValidator` (`config/setup.go:232`) compares the key file against the
key derived from the delegate key, and refuses to start on a mismatch **only
when there is prior signing history** -- the double-sign guard. Genesis is not
and should not be part of that comparison. (There is no `ensureGenesisFiles`
function; the genesis-file handling is `setup.go:114-126`, which writes the file
when absent and otherwise logs "Found genesis file". It does not compare
anything, and that is correct.)

The T7 case that motivated the suggestion was not a bug. A node whose key is not
in genesis block-syncs normally and does not propose -- which is right. It looked
like a dead chain only because it was the *only* node, so nobody proposed. On a
network with peers it would sync fine.

What would have helped is a diagnostic, not a refusal: log at startup when this
node's validator key is not in the genesis set and note that it will not propose
until it registers. That makes a single-node test harness obvious immediately
and costs a joining node nothing.

### 5. Bootstrap node: audius.rickyrombo.com

#### Will it try to connect to the old network?

**Outbound, no** -- provided it runs the step 3 binary. That build replaces
`ProdPersistentPeers` with the two new bootstrap nodes, so there are no
old-network hosts in the baked list to dial, and the writer output's
`addrbook.json` is empty, so nothing else seeds them. (This section previously
said otherwise and prescribed an env-var suppression; that advice assumed the
node would run the *existing* binary with only genesis swapped, which step 3 no
longer does.)

**Inbound, yes, and you cannot stop it.** Old-network nodes have this host in
their own address books and will keep dialing it, retried every 15s
(`setup.go:181`). Every one of those connections is **rejected at the handshake**
on the `NodeInfo.Network` mismatch -- no blocks, no state, negligible bandwidth.
What remains is dial churn and noisy logs on both sides until those address book
entries age out. No env var on this box affects it, because the dialing is
happening elsewhere.

`OPENAUDIO_PERSISTENT_PEERS` is still worth setting empty at step 4, but for the
narrower reason given there: the second bootstrap node does not exist yet.

#### Do the bootstrap lists need code changes?

**Yes, two**: `ProdPersistentPeers` and `ProdStateSyncRpcs`. On this box both can
be overridden by env var, but the fleet only consumes the container, so the
constants must change in the shipped image. Note `audius.rickyrombo.com` is
**not** in `ProdStateSyncRpcs` today — that list is `creatornode.audius.co`,
`rpc.audius.co`, `v.monophonic.digital`.

#### Fresh DB directory + new chain artifacts — what breaks?

- **Chain data**: nothing to do. `RootDir/<chainID>` puts the new chain in a new
  directory beside the old one. Keep the old directory until rollback is off the
  table.
- **Node identity**: keep the existing `node_key.json`, since its ID is what goes
  into `ProdPersistentPeers`. A regenerated one invalidates the entry you shipped.
- **Validator key**: must match genesis (§3), or no blocks.
- **Mediorum**: safe — presence comes from the bucket, not the DB, so a cleared
  `blobs` table costs a re-list rather than re-downloads. Delist state rebuilds
  itself from the trusted notifier (§2); nothing needs carrying across by hand.

#### Config for full history and serving snapshots

```
OPENAUDIO_ARCHIVE=true                       # no pruning, keep every block
OPENAUDIO_STATE_SYNC_SERVE_SNAPSHOTS=true    # default is false
OPENAUDIO_STATE_SYNC_ENABLE=false            # this node is the source
```

Set `BlockInterval` to 20,000 rather than leaving the 100,000 default, and keep
`Keep` at 2 (Runbook step 4). At the default the first snapshot does not exist
until height 100,000 — the catch-up path rounds down to the interval grid, which
yields 0 below the first boundary — so nothing can state sync onto the new chain
for the better part of a day, which is also the window in which the fewest nodes
are on it.

It is a producer-side setting: the three uses are all in snapshot creation
(`state_sync.go`), and consumers discover snapshots through `ListSnapshots`, so
lowering it on the bootstrap nodes needs no agreement from anyone else. Do not
lower it so far that snapshots rotate out from under a syncing node: retention is
`Keep × BlockInterval`, and `pruneSnapshots` deletes by name order with no regard
for restores in flight. Size it against a measured restore time — the allowlist
is ~46 GB on the migrated chain, nearly all of it `core_transactions`.

Confirm free disk first: `createSnapshot` silently skips when free space is below
`SnapshotMinFreeBytes`, default **80 GiB** (`config.go:48`).

### 6. The rest of the fleet

Ordering lives in the Runbook (steps 11–13). The constraints behind it:

- **Publishing the image is the migration.** Genesis is compiled in, so every
  auto-updating node switches as soon as the tag moves. There is no separate
  "enable" step — hence the pinned tag through Phase B.
- **A snapshot must exist first.** A node that joins before height 100,000
  block-syncs 5,818 migration blocks instead of restoring a dump, which is the
  churn and egress spike the whole ordering exists to prevent.
- **Two snapshot servers, not one.** CometBFT rejects `len(RPCServers) < 2`, and
  the light client needs a witness besides the primary, so two must be
  *responding* — not merely configured.
- **Disk carries both chains** until the old directory is removed. Tell
  operators explicitly not to delete the old one early; it is the rollback path.

### 7. Can these env vars be set on rickyrombo today?

Yes mechanically — all of them are read through `env.Get` at config load, so
they need no release. But they apply to the **old** chain today, and the effects
differ:

- `OPENAUDIO_ARCHIVE=true` — safe and reversible, but it only stops *future*
  pruning; it will not recover already-pruned history. Watch disk on a ~24M-block
  chain.
- `OPENAUDIO_STATE_SYNC_SERVE_SNAPSHOTS=true` — works, costs periodic `pg_dump`
  plus snapshot disk. Largely pointless today since this host is not in
  `ProdStateSyncRpcs`, so nobody asks it for snapshots.
- `OPENAUDIO_STATE_SYNC_BLOCK_INTERVAL=1000` — **do not set this on the old
  chain.** At ~24M blocks it triggers a full `pg_dump` every 1,000 blocks, i.e.
  roughly every 17 minutes, forever.

Recommendation: set them at new-chain cutover, not before. The only one worth
turning on early is `ARCHIVE`, and only if disk headroom is comfortable.

### 8. Relay / write cutover

The API used to copy writes to the new chain itself: the relay enqueued each
confirmed transaction into `new_chain_queue` and a flusher forwarded it. That
missed every write that does not pass through `/relay`, such as the v1 write
endpoints (`sendTransactionWithSigner`), DDEX, and direct submissions, and it
never carried plays. The mirror (step 11) replaced it by reading the old
chain's blocks, which capture every source by construction, and the API's
queue and flusher are removed by [api#1063](https://github.com/AudiusProject/api/pull/1063).

The write cutover is therefore a single switch: once the mirror is at the tip,
point the API's writes at the new chain (step 14). Nothing before that touches
the API's write path.

### 9. Rollback

Ship the previous image. The old chain's data directory is untouched at
`RootDir/audius-mainnet-alpha-beta`, so nodes resume where they left off.

**But that only covers the blockstore.** Postgres is shared between the chains
(§2), and joining the new chain truncates it, so a rolled-back node comes up
with the old chain's blocks on disk and the *new* chain's app state in Postgres.
CometBFT would ask the app for its height, get the new chain's, and try to
replay the old chain's blocks forward over incompatible state — an app-hash
mismatch almost immediately.

So rollback is only free for nodes that have **not yet joined** the new chain.
Once a node has state-synced, recovering the old chain means restoring its
database or re-syncing from scratch. Three consequences for the plan:

- **Take a Postgres backup on each node immediately before it switches.** That
  is what turns rollback back into a bounded operation, and it costs one dump.
- Roll out in waves. Every node that has switched is a node whose rollback now
  has a real cost, so keep the un-switched population large until confidence is
  high.
- **Hold back old-chain snapshot servers** (below). This is the cheap fix: it
  turns rollback from "restore a backup" into "state sync back".

#### Keep at least two nodes on the old chain

A rolled-back node can recover by state-syncing the old chain again — the
restore truncates Postgres and repopulates it with old-chain state, which is
exactly the repair needed. That requires old-chain snapshot servers to still
exist, with two constraints:

1. **At least two of them.** CometBFT rejects `len(cfg.RPCServers) < 2` with
   `ErrNotEnoughRPCServers` (`cometbft/config/config.go:1060`). One anchor is
   not enough.
2. **They must already be in the old image's `ProdStateSyncRpcs`** —
   `creatornode.audius.co`, `rpc.audius.co`, `v.monophonic.digital` — because a
   rolled-back node runs the old binary and only looks there. Holding back
   `audius.rickyrombo.com` would not help; it is not in that list.

With four controllable nodes, both sides sit exactly at the minimum: two old
(rollback anchor), two new (`rickyrombo` plus one). There is no slack on either
side for the duration, which is worth naming as a known thin spot.

Cross-chain contamination is prevented, but by CometBFT rather than by us: the
light client verifies commits against `trustedHeader.ChainID`
(`cometbft/light/verifier.go:56`) and the chain ID is inside the vote sign
bytes, so a new-chain snapshot cannot verify on an old-chain node. Note that
`OfferSnapshot` does *not* check the `ChainID` carried in the snapshot metadata
(`abci.go`), so this protection is entirely CometBFT's — prove it in a drill
rather than assume it.

Two things to verify rather than assume: `ServeSnapshots` defaults to **false**,
so confirm it is actually on for the held-back nodes; and `Keep = 2` snapshots
at a 100,000-block interval on a ~1s chain is roughly a two-day rollback window,
beyond which recovery is a full re-sync regardless.

**Mirroring does not compromise rollback.** The mirror only reads the old
chain, so the old chain stays complete no matter how far it has got. Stopping
it is always reversible: it resumes from its cursor.

The point of no return is when the API **stops writing to the old chain**.
From then on the old chain is missing data and rolling back loses it. That is
the step to announce and gate — not the mirror.

### 10. Open questions

- One ephemeral bootstrap validator rotated out later, or several real ones in
  genesis? The former needs no writer change (§4).
- Who runs the production genesis, on what hardware, and does the writer machine
  holding the validator key raise a custody concern worth designing around?
- Does anything besides the delist tables count as operator state that the
  migration does not reconstruct?

### 11. The API indexer is the same ETL, and that is the problem

`api/` embeds `github.com/OpenAudio/go-openaudio/pkg/etl` and runs it as its
indexer (`indexer/indexer.go:92`), so its resume semantics are the ones in this
repo.

**It cannot currently be told where to start.** `indexer.go` calls `SetConfig`,
`SetDBURL`, `SetCheckReadiness` and the hooks, but never
`SetStartingBlockHeight`, and there is no config plumbed for it. So it always
takes the resume path:

    SELECT MAX(block_height)::bigint FROM etl_blocks HAVING MAX(block_height) IS NOT NULL

That query has **no `chain_id`** — `etl_blocks` is `(id, proposer_address,
block_height, block_time)`. Pointed at the new chain it therefore resumes at the
old chain's height, roughly 24M, against a chain at ~100,000, and polls for a
block that will not exist for years. It fails silently, as a stall.

There *is* a chain-aware fallback, and it is unreachable in exactly this case.
Only when `GetLatestIndexedBlock` returns `pgx.ErrNoRows` does the indexer fall
through to `SELECT MAX(height) FROM core_indexed_blocks WHERE chain_id = $1`
(`indexer.go:302`). On any database that has indexed the old chain, `etl_blocks`
is populated, so the first query answers and the chain-aware path never runs.
That is why the failure is a silent stall rather than an obvious error: the code
that would have caught it is one branch away.

The mechanism exists upstream and takes precedence over the resume
(`indexer.go:290`):

    if e.startingBlockHeight > 0 {
        latestHeight = e.startingBlockHeight - 1   // "starting from explicit height, not resuming"
    } else {
        latestHeight, err = e.db.GetLatestIndexedBlock(...)
    }

So the change is small — expose a start height in `api/config` and pass it to
`SetStartingBlockHeight` — but it must land before the cutover. [api#1028](https://github.com/AudiusProject/api/pull/1028) does
this, along with the matching end height. Note that both
bounds are one-shot: nothing consumes them, so they must be cleared afterwards
or every restart re-indexes from the start height and duplicates plays.

#### Why the handover point matters

Skipping to the new chain's height `H` is safe for everything *below* it:
those blocks are either the migration backfill or old-chain writes the mirror
had already replayed, all of which the old indexer indexed.

The hazard is the overlap. A write mirrored after `H` was read is indexed
again from the new chain if the old indexer had already indexed it. Entity
handlers are largely upserts and survive that, but `InsertPlay`
(`etl/db/writes.sql.go:110`) is a bare `insert ... values` with no
`ON CONFLICT`, so plays duplicate. Deriving `H` from the last mirrored
transaction at or below `X` leaves no overlap → [Appendix I](#i-the-indexer-boundary).
