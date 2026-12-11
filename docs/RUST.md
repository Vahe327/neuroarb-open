# Rust components

| Component | Path | Chain | Binary |
|---|---|---|---|
| Avalanche arbitrage bot | `neuroarb-avax/` | Avalanche C-Chain (43114) | `neuroarb_avax` |
| Sonic arbitrage bot | `neuroarb-sonic/` | Sonic (146) | `neuroarb_sonic` |
| Solana program | `Contrackt/solana/flash_arb.rs` | Solana | none (on-chain program) |

The two bots are the arbitrage implementation in use for their chains. The Go backend disables its own Avalanche and Sonic arbitrage executors in `internal/app/app.go` and keeps those chains for liquidations and shared services. The bots do not share a Rust crate; each is a separate Cargo project using Tokio, Alloy and Axum.

Nothing was built or run while this document was written.

## How the bots connect to the rest

- The Go API server opens a WebSocket client to each bot (`StartAvaxRustProxy` and `StartSonicRustProxy` in `internal/api/server.go`, local ports 8081 and 8082) and rebroadcasts messages to the web client. `execution_monitor` payloads are cached and merged into the Go broadcast.
- PostgreSQL: the Avalanche bot reads and writes the `token_checks` table that the Go backend creates. The Sonic bot reads a `sonic_pools` table.
- Redis and ClickHouse are used for output only (keys and tables below). The bots expose no control interface: they cannot be started, stopped or reconfigured through the API.

## neuroarb-avax

### Pipeline

1. `load_pools_from_contract` reads the pool registry of the deployed `ArbitrumFlashBot`.
2. `scan_reserves_batch` reads reserves with `scanReserves` (1000 pools per call, 4 calls in parallel). Pools that fail or have no liquidity are deactivated.
3. `HoneypotScanner::scan_pools_cached` checks tokens not yet in `token_checks` with the `HoneypotChecker` contract through `eth_call`.
4. `AvalancheGraph::build_with_filter` precomputes circular routes of 2 to `max_hops` (at most 4) from 45 base tokens. The graph is rebuilt every 100 blocks.
5. `chain/events.rs` subscribes to pool logs and marks pools as changed. Each new block rescans changed pools, with a full scan every 50 blocks and a polling fallback after 10 seconds without a block.
6. `Detector::evaluate_block` evaluates routes through changed pools (at most 200,000 per block) with local AMM math (`chain/simulation.rs`) and a search for the best flash amount (`graph/evaluator.rs`).
7. `Executor::run` skips recently sent routes and blacklisted tokens, picks a flash source (`select_flash_source`: Balancer, then Aave V3), simulates with `simulateRoute`, checks Liquidity Book pools with `getSwapOut`, compares the net result with `min_profit_usd`, and sends `executeWithoutCheck` as an EIP-1559 transaction. `minProfit` is raised to at least 90% of the simulated profit. Five consecutive reverts pause execution for 30 seconds.

Without `AVALANCHE_WALLET_PRIVATE_KEY` the bot runs in dry-run mode and sends nothing. With a key it still needs an open [transaction gate](GO_BACKEND.md#transaction-gate): the Go backend must be running in `auto` mode, not paused or stopped.

The AVAX price comes from CoinGecko, with a WAVAX/USDC pair as fallback. A second task (`scanner/rescan.rs`) re-checks tokens marked as honeypots every 30 minutes.

### Interfaces

- HTTP and WebSocket (`src/api/mod.rs`, `api.listen_addr`): `GET /ws`, `GET /api/v1/health`, `GET /api/v1/stats` (static response).
- WebSocket message types sent: `subscribed`, `onchain_eval`, `opportunity`, `trade_update`, `execution_monitor`, `pong`, `system_status`. Accepted: `ping`, `get_status`.
- Redis: `<prefix>reserves:avalanche:<dex>_<token0>_<token1>`, TTL 30 s.
- ClickHouse: creates `trades` and `daily_stats`; inserts into `trades`.
- PostgreSQL: `token_checks`.

### Run

```bash
cd neuroarb-avax
cargo build --release
./start.sh            # start | stop | restart | status | logs
```

The binary takes the config path as its first argument (default `config.yaml`). PostgreSQL and Redis must be reachable or startup fails. `start-avax-rust.sh` in the repository root also builds and runs the bot; it requires a `.env` file in the root.

## neuroarb-sonic

### Pipeline

Startup (`src/main.rs`):

1. Connect over IPC (preferred), HTTP and WebSocket (`chain/client.rs`).
2. Load the registry from `SonicFlashBot`, add `dex_name` and stable flags from `sonic_pools`, and scan all reserves.
3. Query which tokens the BEETS vault holds (`discover_flashable_tokens`). Routes still start only from the 12 hard-coded base tokens.
4. Build the route graph (`graph/builder.rs`: 2 to 4 hops, at most 500,000 routes).
5. Start background tasks: honeypot check (`token_checker.rs`: GoPlus API, then balance and transfer simulation), event polling with `eth_getLogs`, pool discovery, historical transaction scan, price and balance refresh, API server, mempool subscription.

The main loop reacts to three triggers:

- **Pool events**: routes through changed pools are screened with batched `simulateRoute` calls via Multicall3 and the best candidate is executed.
- **Pending transactions** (`mempool/`): if the swap can be decoded (`backrun.rs`), its price impact is applied to a copy of the reserves and affected routes are evaluated locally, with gas set relative to the victim transaction. Otherwise the affected routes are simulated on chain.
- **New blocks**: routes through changed pools, with a full pass every 100 blocks.

Candidates from the batch screen are confirmed with an `eth_call` of `executeWithoutCheck`.

`execute_opportunity` (`executor.rs`) then applies the blacklist and profit thresholds, picks a flash source (`flash_source.rs`: BEETS vault, V3 flash, Aave V3, V2 flash swap, with an inversion attempt for two-leg routes), sends `executeWithoutCheck` with a `minProfit` equal to 0.001 USD in the flash token, and tracks the receipt (`receipt.rs`), computing realised profit from `Transfer` events. Routes that fail or lose are put on cooldown; repeated reverts trigger a circuit breaker. Routes containing the staked-Sonic tokens are excluded.

Without `SONIC_WALLET_PRIVATE_KEY` no transactions are signed. With a key, signing and sending (trades, backruns and pool registration) also need an open [transaction gate](GO_BACKEND.md#transaction-gate).

### Pool discovery sends transactions

With `discovery.enabled` (the default), `discovery/` scans 10 DEX factories plus a hard-coded list of pools, listens for new pool events and registers new pools in the contract with `registerPool` / `registerPoolBatch`. This costs gas and requires the wallet to be the contract owner. Each batch is dry-run first.

### Interfaces

- HTTP and WebSocket (`src/api/mod.rs`): `GET /ws`, `GET /health`, `GET /api/stats`, `GET /api/trades?limit=` (read from chain), `GET /metrics` (Prometheus).
- WebSocket message types sent: `subscribed`, `execution_monitor` (includes wallet and contract addresses and balances), `trade_update`, `opportunity`, `onchain_eval`, `chain_event`, `pong`, `system_status`. Accepted: `ping`, `get_status`.
- Redis under `<prefix>sonic:`: `prices:<token>`, `stats`, `block`, `pending_tx`; publishes to the `events` channel.
- ClickHouse: `sonic_trades`, `sonic_opportunities`, `sonic_scanner_stats`.
- PostgreSQL: reads `sonic_pools`.
- File: the permanent token blacklist at `blacklist.persistent_file`.

### Run and test

```bash
cd neuroarb-sonic
cargo build --release
./start.sh            # start | stop | restart | status | logs | build
```

The binary accepts `--config <path>`. Redis, ClickHouse and PostgreSQL must be reachable at startup.

```bash
cargo test                          # unit tests; integration tests skip themselves
INTEGRATION=1 cargo test            # also runs tests/ against a local Sonic node
```

`neuroarb-avax` has no tests.

## Solana program

`flash_arb.rs` is an Anchor program (module `flash_arbitrage`). It performs no swaps and takes no flash loan. It is meant to wrap swap instructions inside one transaction:

| Instruction | Effect |
|---|---|
| `initialize` | Creates the `BotState` PDA for an owner |
| `pre_trade_snapshot` | Records a token account balance in a `TradeSnapshot` PDA |
| `post_trade_verify` | Fails unless the balance grew by at least `min_profit`; closes the snapshot |
| `verify_profit` | Same check without closing the snapshot |
| `verify_and_withdraw` | Same check, transfers the profit to the owner, closes the snapshot |
| `set_brain`, `pause`, `unpause`, `withdraw_token`, `withdraw_sol` | Owner administration |

Snapshots expire after 60 seconds; the declared route length must be 1 to 5. If verification fails, the whole transaction, including the swaps, is rolled back.

`deploy.sh devnet|mainnet` generates a program keypair, writes its address into `declare_id!` and `Anchor.toml`, builds and deploys.

## Limitations

### Both bots

- Stop control is only the gate file: while it is closed the bot keeps scanning and simulating, and logs each refused send as an error.
- The API servers listen on all interfaces by default and have no authentication. The Sonic server also allows any CORS origin. Restrict them with a firewall.
- Both depend on a locally reachable node; the default URLs point to localhost.
- The shipped config files leave the contract address empty. Set `AVALANCHE_FLASH_BOT_ADDRESS` or `SONIC_FLASH_BOT_ADDRESS`, or fill in `executor.contract_address`.

### Avalanche

- ClickHouse trade inserts serialise the `Decimal128` columns as strings, which the row format of the client library does not accept for these columns; these inserts are expected to fail.
- A confirmed transaction is reported with the expected profit, not a measured one.
- For the Aave source, the net-profit check ignores the 0.05% fee, and the 90% `minProfit` floor overrides the fee adjustment; trades whose fee exceeds 10% of the simulated gross profit revert. See also the `setAavePool` note in [CONTRACTS.md](CONTRACTS.md).
- `verify_lb_pools` quotes every Liquidity Book pool with the flash amount, even when the pool is a later hop using a different token.
- One failed simulation blocks all non-core tokens of the route for 10 minutes; the intended threshold of three failures only extends the block to one hour.
- Dead-pool tracking needs three calls but runs once at startup, so no pool is ever permanently blacklisted by it. `temp_blacklist_pool` is never called.
- The initial honeypot scan tests every token against WAVAX on one V2 router, so tokens without such a pair are marked as honeypots in the shared table. The re-scanner cannot match V3 pools to a router (they are labelled generically), and tokens it releases stay in the in-memory blacklist until restart.
- Prices of some base tokens are fixed constants in `get_base_token_price`; unknown tokens are valued at 1 USD.
- Fluid and Balancer V3 pool types are modelled in the bot but cannot be executed by the contract.

### Sonic

- The simulation used to confirm trades includes funds already held by the contract (see [CONTRACTS.md](CONTRACTS.md)), so results can be falsely positive.
- The event-driven fast path does not check the circuit breaker, the route and pool cooldowns or the per-cycle transaction limit used by the block path.
- The on-chain `minProfit` floor (0.001 USD) does not account for gas.
- `sonic_pools` is not created or filled by any code in this repository. Without it the bot starts, but DEX names and Solidly stable flags are missing.
- The historical and per-block transaction history uses a fixed local RPC URL, ignoring the configuration.
- Config keys that are parsed but have no effect: the whole `gas` section, `flash.*` (addresses are compiled in), `honeypot_check.tax_threshold_bps`, `transfer_concurrency`, `min_reserve_usd`, `scanner.full_scan_interval_blocks`, `min_pool_liquidity_usd`, `stale_timeout_secs`, `background_refresh_blocks`, `backrun.gas_multiplier_pct`, `chain.block_time_ms`, `chain.dag_aware`, `executor.max_slippage_pct`, `max_flash_amount_usd`, `fire_and_forget`, `scan_deadline_ms`.
- The `scanner/` module (`PoolScanner`, `HoneypotDetector`) and `handle_potential_honeypot` are compiled but never used.
- `executor.simulation_before_send: false` disables execution entirely rather than sending without simulation.
- `chain/simulation.rs` declares an `execute` method that `SonicFlashBot` does not have; it is not sent.
- The integration tests declare an older layout of `getPoolBatch` than the current contract and use a fixed contract address and node URL.

### Avalanche config keys without effect

`chain.block_time_ms`, `executor.max_slippage_pct`, `executor.simulation_before_send` (simulation always runs), `api.ws_broadcast_buffer`.

### Solana program

- The tree has no Cargo manifest or Anchor `programs/` layout, so `anchor build` does not work as is.
- `declare_id!` and `Anchor.toml` hold placeholders until `deploy.sh` replaces them.
- The snapshot records the token mint, not the token account, so verification can be run against another account of the same mint owned by the bot.
- `verify_profit` leaves the snapshot open; it can be called again and increases the trade counters each time.
- Only an authorised signer's transaction is checked; the program cannot ensure that a snapshot is followed by a verification.
