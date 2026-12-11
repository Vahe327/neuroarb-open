# Go backend

The Go module is `neuroarb` (`go.mod`). The main program is `cmd/neuroarb`. It scans prices, detects arbitrage opportunities, runs on-chain executors for some EVM chains, monitors lending protocols for liquidations, and serves the REST and WebSocket API used by the web client.

See also [ARCHITECTURE.md](ARCHITECTURE.md) and [CONFIGURATION.md](CONFIGURATION.md).

## Commands

| Command | Purpose |
|---|---|
| `cmd/neuroarb` | The backend. Flags: `-config` (default `configs/config.yaml`), `-validate`, `-version`. |
| `cmd/configure_arbitrum_contract` | One-off setup of an already deployed Arbitrum flash bot contract. It sends transactions and does not pass the transaction gate. Requires `RPC_ARBITRUM`, `DEPLOYER_PRIVATE_KEY`, `FLASH_ARB_CONTRACT_ARBITRUM`, `BOT_BRAIN_ADDRESS`. |
| `cmd/latencybench` | Measures call latency of the on-chain execution path against a real node. |
| `cmd/liq_bench` | Measures read-call latency of the liquidation path against a real node. |
| `cmd/gen_desc` | Prints a protobuf descriptor for the flash-amount messages. |

## Process behavior

`main` in `cmd/neuroarb`:

- redirects stderr to `logs/neuroarb_crash.log` if the `logs/` directory exists;
- sets `GOMAXPROCS` to at most 3 and, if the `cpulimit` tool is installed, throttles itself with it;
- sets a 4 GB soft memory limit;
- serves `pprof` on `127.0.0.1:6060`;
- loads `.env` from the working directory, then the YAML configuration;
- writes rotating logs to `logs/neuroarb.log`;
- reloads the global configuration on `SIGHUP` (a reloaded `trading.mode` other than `auto` closes the transaction gate; a reload never opens it), and stops cleanly on `SIGINT` or `SIGTERM`.

## Startup order

`App.Start` in `internal/app/app.go` first initialises the [transaction gate](#transaction-gate), then:

1. `initStorage` connects Redis, ClickHouse and PostgreSQL. A failure of any of them is a warning, not a fatal error.
2. `initState` creates the in-memory state manager (backed by Redis when available).
3. `initBlockchainClients` creates TON, EVM and Solana clients, loads wallets from environment variables and starts the optional streams.
4. `initCoreServices` creates the scanner, detector, risk manager, security checker, executor, the per-chain on-chain executors, the liquidation monitor, the execution loop, pool discovery and the balance syncer.
5. `initNeuralBrain` creates the memory layers, the in-process "brain", the sandbox simulator, the hard-limit flags and the gRPC client for the Python service. If the socket `/tmp/neuroarb_brain.sock` does not exist, it starts `brain_ml/server.py` with `python3`.
6. `initAPIServer` builds the HTTP server and connects to the two Rust bots at `ws://localhost:8081/ws` and `ws://localhost:8082/ws`.
7. `startCoreServices` starts everything. Pool synchronisation for the on-chain executors runs in background goroutines.

## Packages

| Package | Role |
|---|---|
| `internal/app` | Wiring of all components. |
| `internal/config` | YAML configuration with defaults, environment resolution and validation. |
| `internal/limits` | Tuning constants from `configs/limits.yaml`. |
| `internal/txgate` | The switch every signature and broadcast passes. |
| `internal/keyvault` | Encryption of wallet keys at rest. |
| `internal/provider` | RPC endpoints from QuickNode, Alchemy, GetBlock and Chainstack variables, with health checks. |
| `internal/blockchain/evm`, `/solana`, `/ton` | Chain clients, wallets, DEX adapters. |
| `internal/streaming` | QuickNode Streams for EVM and Yellowstone gRPC for Solana. |
| `internal/scanner` | Pool discovery and price collection. |
| `internal/discovery` | Pool lists from DEX APIs and subgraphs, stored in PostgreSQL. |
| `internal/detector` | Two-leg and triangular opportunity detection. |
| `internal/executor` | Trade execution, on-chain executors, liquidations. |
| `internal/executor/keeper` | Beefy and Yield Yak harvest callers. |
| `internal/mev` | CEX-DEX spread executor fed by Binance prices. |
| `internal/security` | Honeypot and token tax checks (GoPlus, honeypot.is, on-chain checker contract). |
| `internal/risk` | Risk assessment, daily statistics, circuit breaker. |
| `internal/flags` | User-set hard limits stored in PostgreSQL. |
| `internal/sandbox` | Trade simulation for EVM and TON. |
| `internal/brain` | In-memory graph of pools and routes that learns from outcomes; gRPC client for Python. |
| `internal/memory` | Short-term (RAM), mid-term (PostgreSQL) and long-term (ClickHouse) history. |
| `internal/services` | Balance syncing, token icons, Balancer token cache. |
| `internal/state` | Prices, reserves, gas and balances shared by all components. |
| `internal/storage/postgres`, `/clickhouse`, `/redis` | Persistence. |
| `internal/api` | Gin HTTP server, handlers, middleware, WebSocket hub. |
| `internal/telegram` | Alert and control bot. |
| `internal/benchmark` | Pipeline latency statistics. |
| `pkg/logger`, `pkg/metrics`, `pkg/utils` | Logging, Prometheus metrics, helpers. |

## Data flow

1. **Prices.** `Scanner.Start` runs per-chain scanning (`scanEVMChain`), TON and Solana scanners, and event subscriptions. For BSC and Avalanche the generic scanner only tracks gas; BSC reserves are pushed into the state by the BSC on-chain executor.
2. **Detection.** `Detector.Start` runs a `detectLoop` for every enabled chain except BSC and reacts to state updates. The BSC executor adds its own findings through `Detector.InjectOnchainOpportunity`.
3. **Filtering.** `Detector.validateOpportunity` applies the numeric thresholds, and `isTokenSafeForTrading` rejects tokens that are blacklisted or cached as honeypots. Unknown tokens are allowed. `EvaluateWithBrain` always approves.
4. **Dispatch.** Detected opportunities go to `ExecutionLoop.Submit`. There is one worker per chain listed in `executor.contract_addresses`. `dispatch` drops opportunities unless the trading mode is `auto` and the transaction gate is open, then applies age, profit, circuit-breaker, gas-budget, liquidity and duplicate checks.
5. **Execution.** `Executor.Execute` routes by chain and by `executor.mode`.
6. **Feedback.** Results of `Executor` trades go to the brain, the risk manager, the flags counters, the Python service and ClickHouse.

## Transaction gate

`internal/txgate` is closed by default. It is open only after `App.Start` has initialised it, while all of these hold: the trading mode is `auto`, there is no pause and no emergency stop, no restart is in progress, and the process is not shutting down.

| Control | Effect |
|---|---|
| `trading.mode` other than `auto` | Closed. The mode can be changed at runtime with `PUT /settings` or `PUT /settings/trading` (owner only). A runtime `dry_run` or `alert` survives a restart; a runtime `auto` does not, the configured mode applies again. A persisted runtime mode overrides the configuration until `auto` is set through the same routes (or `txgate.state` is deleted while the backend is stopped). |
| `POST /control/pause`, `/trading/pause`, `/trading/disable`, Telegram `/pause` | Closed until resumed. Survives a restart. |
| `POST /control/emergency-stop` | Closed until resumed. Survives a restart. |
| `POST /control/resume`, `/trading/resume`, `/trading/enable`, Telegram `/resume` | Clears pause and emergency stop. Does not change the mode. |
| `POST /control/restart` | Closed while it runs. Does not clear a stop. |

Where it is checked:

| Send path | Check |
|---|---|
| All EVM signing: executors, BSC mempool backrun, liquidations, auto-withdraw, CEX-DEX, keepers, pool registration, approvals, DEX routers, API withdrawals | `evm.Wallet` signing methods |
| `EVMClient.SendTransaction` (sequencer and RPC pool), `SendTransactionViaEndpoint`, `SendTransactionSync`, `SendTransactionDirect` | In each method |
| `eth_sendRawTransaction` and `eth_sendBundle` over HTTP to 48.club and MEV Zone | `txgate.Transport` on the HTTP clients |
| TON external messages, including tonutils wallets used for API withdrawals | Wrapper around the liteserver API client, plus `Wallet.Send` and `TONClient.SendTransaction` |
| Solana `sendTransaction` and `sendBundle` | Wrapper around the RPC client, plus wallet signing |
| Exchange orders | None exist; the Binance connection only reads prices |

`internal/txgate/guard_test.go` type-checks the module and fails if signing, broadcasting or client construction appears outside the files listed in it, or if a raw submission method name appears in a new file. It is a test, not a compile-time barrier.

The gate also publishes its state to `$HOME/.neuroarb/txgate` (override: `NEUROARB_TXGATE_FILE`) as `deny`, or `allow <unix expiry>` refreshed every 2 seconds and valid for 10. Stops are persisted next to it in `txgate.state`; an unreadable state file keeps the gate closed. The Rust bots and `contract_executor` read the file before signing or sending, and treat a missing, expired or unreadable file as closed.

## Executor modes

`executor.mode` selects the execution path:

| Mode | Behavior |
|---|---|
| `direct` (also the effective value when unset) | EVM swaps sent to DEX routers one by one (`executeEVM`); TON swaps sent to STON.fi or DeDust (`executeTON`). |
| `contract` | EVM trades go to a `SafeFlashArbitrage` contract through `executeEVMViaContract`; TON trades go to the TON contracts when their addresses are set. Its source is `Contrackt/evm/contracts/SafeFlashArbitrage_FreeOnly.sol`. |
| `onchain` | Per-chain executors that evaluate routes with contract view calls and submit transactions themselves. |

## On-chain executors

Created in `initCoreServices` when `executor.mode` is `onchain` and the corresponding address is set.

| Chain | Type | Status in the code |
|---|---|---|
| Arbitrum | `ArbitrumOnchainExecutor` (`arbitrum_*.go`) | Active. Optionally followed by the CEX-DEX executor (`mev.enabled`). |
| Base | `BaseOnchainExecutor` (`base_*.go`, `flashblocks_client.go`) | Active. Optionally followed by the CEX-DEX executor (`mev.base_enabled`). |
| BSC | `BSCOnchainExecutor` (`bsc_*.go`) | Active, requires `chains.bsc.enabled`. Includes a mempool scanner that backruns pending swaps. |
| Avalanche | `AvalancheOnchainExecutor` (`avalanche_*.go`) | Disabled by `if false` in `initCoreServices`. The Rust bot covers this chain. |
| Sonic | `SonicOnchainExecutor` (`sonic_*.go`) | Disabled by `if false` in `initCoreServices`. The Rust bot covers this chain. |

The pool syncers register pools in the contract with transactions, so with an open gate, starting an on-chain executor spends gas before any trade. With a closed gate registration is skipped.

## Liquidations

`LiquidationMonitor` (`liquidation_*.go`) is created when `liquidation.enabled` is true and `executor.mode` is `onchain`. It watches:

- BSC: Venus (Compound fork), Aave V3 and an Aave V3 fork;
- Avalanche: Aave V3 and Benqi;
- Sonic: Aave V3, optionally with Pyth price updates from the Hermes service.

It tracks borrowers in hot, warm and cold tiers, watches oracle updates in the mempool, and calls `executeLiquidation`, `executeLiquidationMultiHop` or their Pyth variants on the liquidation contract. After a successful liquidation worth at least 10 USD, `auto_withdraw.go` withdraws the tokens from the contract to the wallet.

## Other transaction senders

- `internal/mev`: compares Binance prices with DEX pools and calls `simulateRoute` and `executeWithCheck` on the flash bot.
- `internal/executor/keeper`: calls `harvest` on Beefy strategies (BSC, Avalanche) and `reinvest` on Yield Yak strategies (Avalanche) when `keeper.enabled` is true.
- `internal/executor/anti_mev.go`: holds fixed private-relay URLs per chain used by several senders.

## HTTP API

Base path `/api/v1`, port from `api.port` (default 8080). `GET /health` is outside the base path. A response middleware (`ResponseUnwrapper`) strips the `{success, data}` envelope. Requests are rate limited per IP (`api.rate_limit` per minute).

### Without authentication

| Method and path | Purpose |
|---|---|
| `GET /health` | Health check. |
| `GET /api/v1/status`, `/config`, `/stats` | Status, a reduced configuration view, statistics. |
| `GET /api/v1/opportunities`, `/opportunities/history`, `/opportunities/:id` | Opportunities. |
| `GET /api/v1/prices`, `/security/check`, `/risk/limits`, `/risk/daily` | Prices, token check, risk data. |
| `GET /api/v1/scanner/status`, `/contracts`, `/benchmark`, `/tokens/icon/:chain/:address` | Scanner, configured contracts, latency, icons. |
| `GET /api/v1/brain/{status,stats,nodes,hypotheses,predictions,shards,decisions}` | In-process brain. |
| `GET /api/v1/brain/ml/{stats,chains,recommendations,health}` | Python service data. |
| `POST /api/v1/auth/{login,register,forgot-password,reset-password,refresh}` | Authentication. |

`register` creates the owner account while the database has no users. After that it returns 403 unless `api.allow_registration` or `NEUROARB_ALLOW_REGISTRATION=true` is set. Accounts created that way are not owners. On an existing database the oldest account becomes the owner.

### With a JWT bearer token

Owner only: every `/wallets` route, every `PUT /settings...`, `/control/resume`, `/control/restart`, `/trading/resume` and `/trading/enable`. The other routes accept any account, including the ones that stop trading.

| Group | Routes |
|---|---|
| Session | `POST /auth/logout`, `GET /auth/me` |
| Wallets | `GET /wallets`, `/wallets/:chain`, `/wallets/:chain/deposit`, `/wallets/withdrawals`; `POST /wallets/create`, `/wallets/import`, `/wallets/withdraw` |
| Balances | `GET /balances`, `/balances/:chain`, `/balances/history`; `POST /balances/refresh` |
| Trades | `GET /trades`, `/trades/:id`, `/trades/recent`, `/trades/stats` |
| Settings | `GET /settings`; `PUT /settings`, `/settings/{trading,risk,security,ai,notifications}` |
| Token lists | `GET`, `POST /tokens/whitelist`, `/tokens/blacklist`; `DELETE /tokens/{whitelist,blacklist}/:chain/:address` |
| Control | `GET /control/status`; `POST /control/{pause,resume,emergency-stop,rebalance,restart}` |
| Legacy control | `POST /trading/{pause,resume,enable,disable}` |
| Analytics | `GET /analytics/{daily,pnl,tokens,chains,summary}` |
| Profiling | `GET /debug/pprof/...` (outside the base path) |

### WebSocket

`GET /api/v1/ws`. A client authenticates with an `Authorization` header, the `Sec-WebSocket-Protocol` pair `access_token, <token>`, or a first message `{"type":"auth","data":{"token":"..."}}`. Broadcasts go only to authenticated clients. At most 100 connections.

Client messages: `auth`, `subscribe`, `ping`, `get_status`, `get_opportunities`, `subscribe_logs`, `unsubscribe_logs`.

Server messages include `subscribed`, `pong`, `error`, `system_status`, `opportunities`, `opportunity`, `trade_update`, `alert`, `balance_update`, `scanner_status`, `brain_status`, `brain_ml_stats`, `execution_loop_stats`, `execution_monitor`, `onchain_eval`, `liquidation_stats`, `liquidation_borrowers`, `log_entry`, `log_entry_batch`, and messages forwarded from the Rust bots. Message shapes as the client reads them are described in [FRONTEND.md](FRONTEND.md).

## Storage

- **PostgreSQL:** users and sessions, settings, token lists, wallets (keys encrypted, see below), withdrawals, pools and pairs, token checks, icons, balances, mid-term memory. Tables are created at startup by the Go code.
- **ClickHouse:** opportunities, executions, trades, statistics, risk state, long-term memory. Tables are created at startup; the SQL files in `migrations/clickhouse/` can also be applied with `scripts/migrate.sh`.
- **Redis:** cache for state and balances.

## Wallet keys

Keys created or imported through the API are stored in `wallets.encrypted_key` with AES-256-GCM, under a key derived from `NEUROARB_ENCRYPTION_KEY` with Argon2id and a random salt, and bound to the chain and address. Without that variable, `POST /wallets/create` and `/wallets/import` return 503. Plaintext rows from earlier versions are encrypted in one transaction at the first start that has the variable; until then they cannot be used for withdrawals. No response contains a key.

These keys are used only by `POST /wallets/withdraw`. The executors sign with the `*_WALLET_PRIVATE_KEY` environment variables.

## Telegram and metrics

With `telegram.enabled`, the bot answers only the configured `admin_id` and supports `/start`, `/status`, `/stats`, `/balance`, `/pause`, `/resume`, `/risk`, `/help`. Prometheus metrics are served on `/metrics` at `metrics.port` (default 9090), with names prefixed `neuroarb_`.

## Tests

`make test` runs `go test -v -race -cover ./...`. Some tests in `internal/executor` and `internal/security` contain RPC or HTTP endpoints, so run them only where network access is acceptable. `Makefile.test` has narrower targets, including Foundry fork tests (see [CONTRACTS.md](CONTRACTS.md)).

The database tests in `internal/api` are skipped unless `NEUROARB_TEST_PG_HOST`, `NEUROARB_TEST_PG_PORT` and `NEUROARB_TEST_PG_USER` point to a disposable PostgreSQL server that needs no password; they create and drop their own databases.

At the time of writing the module builds with Go 1.24, `go vet ./...` passes, and the tests of all packages pass without network access (tests that need a live node skip themselves).

## Limitations

### Safety of funds

- A stop cannot recall a transaction or bundle that has already been submitted, and a send that has just passed the check completes.
- Trades made of several transactions (`direct` mode swaps, TON hops, the two transactions in `bsc_mempool.go`) can be cut between steps by a stop, leaving tokens in the wallet.
- A stop does not withdraw funds or pause contracts. API withdrawals are blocked as well; use `scripts/withdraw.sh` by hand.
- Run by hand and not gated: `cmd/configure_arbitrum_contract`, `scripts/withdraw.sh`, the deploy and configure scripts in `Contrackt/`.
- The gate controls this code only. Anyone who holds a key, or a binary built before the gate, can still send. Any process of the same user can write the gate file.
- Setup transactions skipped while the gate is closed (pool registration, factory approval) are not queued; they happen at the next sync or restart.
- The risk manager records results but no execution path asks it for approval.
- The user hard limits (`internal/flags`), the sandbox pre-detection simulation and the brain checks are not applied. They live in the callback passed to `Detector.SetBrainEvaluator`, and the detector never calls it: `EvaluateWithBrain` returns approval unconditionally.
- The Python models are not consulted before execution. `NewExecutionLoop` is called before the ML client is created, so the loop holds a nil client.
- `POST /control/rebalance` only logs the planned trades, yet reports `executed: true` in `auto` mode.

### Security of the API

- On an empty database, whoever reaches `register` first becomes the owner. Create the account before exposing the port.
- On upgrade the oldest account becomes the owner. Check `auth_users` and delete accounts you do not know.
- Accounts other than the owner can still read trades, balances, settings and logs, edit the token whitelist and blacklist, stop trading and use `/debug/pprof`.
- Keys saved by earlier versions were stored in plaintext and returned by the API. Encryption does not undo that, and old values may remain in database files and backups: move the funds to new wallets.
- There is no key export and no rotation of `NEUROARB_ENCRYPTION_KEY`. Losing it loses the keys of wallets created through the API. Its strength is not checked.
- The `*_WALLET_PRIVATE_KEY` variables used for trading are plaintext in the environment and `.env`.
- Withdrawals need no second confirmation.
- The `/brain` and `/brain/ml` routes have no authentication, although a comment in `SetBrainML` says otherwise.
- `get_status` and `get_opportunities` are answered over an unauthenticated WebSocket.
- The default `api.host` is `0.0.0.0`, and the metrics server also listens on all interfaces without authentication.
- Password reset creates a token but no e-mail is sent.

### Unused or disconnected code

- `internal/wallet` (including its AES-GCM keystore) and `internal/storage/sqlite` are not imported by the program.
- The values saved through `/settings/ai` (the AI tab of the client) are stored, but no component reads them.
- `PriorityScanner` runs, but nothing registers its opportunity callback.
- The token discovery approver is commented out.
- The brain graph is held in memory; only its birth time is saved (`data/brain_birth.json`).
- The detector runs an Avalanche loop, but with the Go Avalanche executor disabled nothing feeds Avalanche reserves to it.

### Other

- `Reload` ignores the `-config` path and searches the default locations, so `SIGHUP` and `/control/restart` can load a different file. Most components keep their old settings anyway.
- In `onchain` mode the execution loop skips every chain except Avalanche, BSC and Sonic; with the two Go executors disabled only BSC can execute through it. TON is skipped in this mode.
- Solana has price scanning only; there is no Solana execution in Go.
- The BSC execution-loop worker needs an entry in `executor.contract_addresses` in addition to `executor.bsc_flash_bot_address`.
- `internal/discovery` uses legacy hosted-subgraph URLs that may no longer respond.
- The private-relay URLs in `anti_mev.go` are fixed in code.
