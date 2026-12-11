# Configuration

## Files

| File | Read by | Purpose |
|---|---|---|
| `.env` (from `.env.example`) | Go backend, start scripts, Rust bots, Hardhat | Secrets and endpoints |
| `configs/config.yaml` | Go backend (also scanned by `brain_ml`) | Main configuration. Not in the repository |
| `configs/config.example.yaml` | nothing | Template, currently out of date (see [Limitations](#limitations)) |
| `configs/limits.yaml` | Go `internal/limits` | Tuning constants; built-in defaults apply if absent |
| `configs/avalanche_tokens.json`, `configs/bsc_v3_tokens.json` | Go executors | Token lists for pool discovery |
| `configs/tokens/*.json` | `brain_ml` startup scan | Token metadata |
| `neuroarb-avax/config.yaml`, `neuroarb-sonic/config.yaml` | Rust bots | Bot configuration |
| `neuroarb-client/.env` | Vite | Web client build settings |

## Minimal Go configuration

This file passes `neuroarb -validate`. It starts the API with no chains, no trading and no streams. PostgreSQL is needed for user accounts; ClickHouse for trade history.

```yaml
app:
  name: neuroarb
  environment: development
  log_level: info

trading:
  mode: dry_run

executor:
  mode: direct

chains:
  ton:      { enabled: false }
  bsc:      { enabled: false }
  arbitrum: { enabled: false }
  solana:   { enabled: false }

streaming:
  enabled: false

storage:
  redis:
    host: localhost:6379
    password_env: REDIS_PASSWORD
  clickhouse:
    host: localhost:9000
    database: neuroarb
    username: default
    password_env: CLICKHOUSE_PASSWORD
  postgres:
    host: localhost
    port: 5432
    user: neuroarb
    password_env: POSTGRES_PASSWORD
    database: neuroarb
    sslmode: disable
    max_open_conns: 10
    max_idle_conns: 5

api:
  host: 127.0.0.1
  port: 8080
  jwt_secret_env: JWT_SECRET
```

`ton`, `bsc`, `arbitrum` and `solana` are enabled by default, so disable explicitly what you do not use.

## Go configuration keys

Source: `internal/config/types.go`; defaults in `setDefaults` (`internal/config/config.go`). A key that has a default or appears in the file can be overridden by an environment variable with dots replaced by underscores (for example `TRADING_MODE`).

| Group | Keys |
|---|---|
| `app` | `name`, `environment` (`production` or `development`), `log_level`, `log_format` |
| `chains.bsc`, `.arbitrum`, `.base`, `.avalanche`, `.sonic`, `.evm.<name>` | `enabled`, `chain_id`, `rpc` (`primary`, `ws_primary`, `backup`, `ipc`, `sequencer_url`, `sequencer_ws`, `flashblocks_ws`, `flashblocks_rpc`, `snowsight_ws`, `mev_zone_rpc`, `mev_zone_tip`), `wallet` (`address`, `encrypted_key_path`), `dex.<name>` (`router`, `router_v2`, `factory`, `factory_v2`, `fee`; for `uniswap`: `router_v3`, `factory_v3`, `quoter_v3`) |
| `chains.bsc` extras | `mempool` (`enabled`, `subscribe_pending`, `txpool_polling`, `txpool_poll_interval_ms`, `decode_swap_methods`, `min_value_usd`, `max_pending_age_ms`), `executor` (`flashloan_only`, `min_profit_usd`, `max_gas_gwei`, `gas_tip_gwei`, `max_hops`, `simulation_before_send`, `phantom_profit_threshold`), `bloxroute` (`enabled`, `ws_url`, `auth_header`) |
| `chains.ton` | `enabled`, `liteservers[]` (`host`, `public_key`), `wallet`, `dex.stonfi` (`router_address`, `factory_address`, `pton_wallet`), `dex.dedust` (`vault_address`, `factory_address`), `tonapi_key` |
| `chains.solana` | `enabled`, `rpc` (`primary`, `ws_primary`, `backup`, `ws_backup`), `wallet`, `dex.raydium`, `.orca`, `.jupiter` (`program_id`, `pools`, `fee`; Jupiter also `dlmm_program_id`) |
| `providers` | `health_check_interval`, `max_consecutive_errors`, `quicknode_rps`, `getblock_rps`, `chainstack_rps`, `only_evm_chains` |
| `streaming` | `enabled`, `reconnect_interval`, `max_reconnect_attempts`, `yellowstone` (`enabled`, `commitment_level`) |
| `trading` | `mode` (`dry_run`, `alert`, `auto`), `base_assets`, `min_spread_bps`, `min_spread_pct`, `min_liquidity_usd`, `max_slippage_pct`, `min_profit_usd`, `max_gas_cost_usd`, `max_price_impact_pct`, `max_position_usd`, `max_trade_usd`, `max_daily_loss_usd`, `max_gas_price_gwei`, `scan_interval`, `execution_timeout`, `opportunity_ttl`, `balance_update_interval`, `gas_update_interval`, `{ton,bsc,arbitrum,solana}_target_allocation` |
| `risk` | `max_position_pct`, `max_daily_volume_usd`, `max_daily_loss_usd`, `max_daily_loss_pct`, `max_total_loss_usd`, `max_consecutive_losses`, `max_trades_per_day`, `max_trades_per_hour`, `min_time_between_trades`, `max_gas_price_gwei`, `min_liquidity_ratio`, `circuit_breaker_cooldown` |
| `security` | `enable_honeypot_check`, `honeypot_cache_ttl`, `max_tax_threshold`, `min_safety_score`, `use_goplus`, `goplus_api_key_env`, `use_honeypot_is`, `blacklist_tokens`, `blacklist_creators`, `whitelist_tokens`, `honeypot_checker_addresses`, `batch_scan_interval`, `batch_size`, `batch_concurrency` |
| `executor` | `mode` (`direct`, `contract`, `onchain`), `contract_addresses.<chain>` (also `ton`, `ton_multihop`), `{arbitrum,base,avalanche,bsc,sonic}_flash_bot_address`, `gas_price_multiplier`, `max_gas_price`, `max_gas_price_{arbitrum,base,avalanche,bsc,sonic}`, `max_slippage`, `tx_timeout`, `confirmation_blocks`, `max_retries`, `scan_pools_max`, `min_profit_after_gas_usd`, `min_profit_after_gas_sonic_usd`, `sonic_feem_gas_discount`, `max_flash_amount_usd`, `optimal_amount_iterations`, `min_pool_liquidity_usd`, `safety_margins` (`v2`, `v3`, `algebra`, `lb`, `solidly`), `max_hops_{bsc,avalanche,sonic}`, `failed_route_cooldown_blocks`, `failed_route_sim_revert_cooldown` |
| `execution_loop` | `enabled`, `min_profit_usd`, `max_daily_gas_loss_usd`, `circuit_breaker_max`, `circuit_breaker_pause`, `max_flash_amount_usd`, `min_flash_amount_usd` |
| `mev` | `enabled`, `base_enabled`, `avalanche_enabled`, `binance_symbols`, `base_binance_symbols`, `avalanche_binance_symbols`, `min_spread_pct`, `max_spread_pct`, `min_profit_usd`, `cooldown_ms`, `circuit_breaker_max` |
| `liquidation` | `enabled`; per chain (`bsc`, `avalanche`, `sonic`): `<chain>_enabled`, `_contract_address`, `_min_profit_usd`, `_max_gas_gwei`, `_max_repay_usd`, `_historical_lookback_blocks`, `_dedicated_rpc`; `venus_comptroller`, `venus_oracle`, `aave_v3_pool`, `benqi_comptroller`, `benqi_oracle`, `sonic_aave_v3_pool`, `sonic_pyth_enabled`, `sonic_pyth_oracle`, `sonic_pyth_hermes_url`, `borrower_scan_interval_ms`, `max_tracked_borrowers`, `hf_cold_threshold`, `hf_warm_threshold`, `speculative_hf_threshold`, `price_drop_emergency_pct`, `price_drop_window_sec`, `circuit_breaker_max`, `circuit_breaker_pause_sec`, `not_profit_cooldown_sec`, `simulate_before_send`, `gas_safety_multiplier` |
| `keeper` | `enabled`, `min_profit_usd`, `scan_interval_seconds`, `max_concurrent_calls`, `beefy.{bsc,avalanche}` (`enabled`, `min_tvl_usd`), `yield_yak.avalanche` (`enabled`, `min_reward_usd`) |
| `storage.postgres` | `host`, `port`, `user`, `password_env`, `database`, `sslmode`, `max_open_conns`, `max_idle_conns`, `conn_max_lifetime` (no defaults) |
| `storage.redis` | `host`, `password_env`, `db`, `pool_size` |
| `storage.clickhouse` | `host`, `database`, `username`, `password_env` |
| `telegram` | `enabled`, `token_env`, `chat_id`, `admin_id`, `notify_on_opportunity`, `notify_on_execution`, `notify_on_error`, `notify_on_risk_event`, `min_profit_notify` |
| `api` | `host`, `port`, `rate_limit` (requests per minute, an integer), `allowed_origins`, `api_keys`, `jwt_secret_env`, `read_timeout`, `write_timeout` |
| `metrics` | `enabled`, `port` (default 9090) |
| `wallet` | `keystore_path`, `auto_lock_timeout`, `balance_refresh_enabled` |
| `encryption` | `key_env`, `algorithm` |

If `api.allowed_origins` is empty or `*`, the server replaces it with the local development origins (ports 3000 and 5173) plus the values of `CORS_ALLOWED_ORIGINS`.

Validation requires the contract address when BSC or Sonic liquidations are enabled.

## `configs/limits.yaml`

Top-level groups: `provider`, `rpc_pool`, `scanner`, `brain`, `detector`, `executor`, `risk`, `security`, `state`, `storage`, `trading_hours`. The file itself and `internal/limits/limits.go` list the individual values.

## Environment variables: Go backend

### Wallet keys

A chain without its key cannot sign transactions.

`TON_WALLET_PRIVATE_KEY`, `BSC_WALLET_PRIVATE_KEY`, `ARB_WALLET_PRIVATE_KEY`, `BASE_WALLET_PRIVATE_KEY`, `AVALANCHE_WALLET_PRIVATE_KEY`, `SONIC_WALLET_PRIVATE_KEY`

### Contract addresses

| Variable | Sets |
|---|---|
| `ARBITRUM_FLASH_BOT_ADDRESS`, `BASE_FLASH_BOT_ADDRESS`, `AVALANCHE_FLASH_BOT_ADDRESS`, `SONIC_FLASH_BOT_ADDRESS` | `executor.<chain>_flash_bot_address` |
| `FLASH_ARB_CONTRACT_BSC`, `_ARBITRUM`, `_POLYGON`, `_BASE`, `_AVALANCHE`, `_SONIC` | `executor.contract_addresses.<chain>` |

`SONIC_FLASH_BOT_ADDRESS` also fills `contract_addresses.sonic` if empty. The BSC flash bot address is set only in YAML (`executor.bsc_flash_bot_address`).

### Secrets named by the configuration

The YAML gives the variable name; these are the usual ones: `JWT_SECRET` (`api.jwt_secret_env`; without it a random secret is generated at each start), `NEUROARB_ENCRYPTION_KEY` (`encryption.key_env`; wallet keys saved through the API are always encrypted with `NEUROARB_ENCRYPTION_KEY`), `POSTGRES_PASSWORD`, `REDIS_PASSWORD`, `CLICKHOUSE_PASSWORD`, `TELEGRAM_BOT_TOKEN`, `GOPLUS_API_KEY`.

### Safety switches

| Variable | Purpose |
|---|---|
| `NEUROARB_ENCRYPTION_KEY` | Encrypts API wallet keys. Without it, keys cannot be stored or used for withdrawals. |
| `NEUROARB_ALLOW_REGISTRATION` | `true` allows accounts besides the owner. Same as `api.allow_registration`. Default off. |
| `NEUROARB_TXGATE_FILE` | Location of the [transaction gate](GO_BACKEND.md#transaction-gate) file, default `$HOME/.neuroarb/txgate`. Set the same value for the Go backend and the bots. |

### RPC providers and data services

| Variable | Purpose |
|---|---|
| `QUICKNODE_ENDPOINT`, `QUICKNODE_TOKEN` | QuickNode multichain endpoint |
| `ALCHEMY_API_KEY`, `GETBLOCK_API_KEY`, `CHAINSTACK_API_KEY` | Other providers |
| `QUICKNODE_<P>_HTTP`, `QUICKNODE_<P>_WS`, `ALCHEMY_<P>_HTTP`, `ALCHEMY_<P>_WS`, `GETBLOCK_<P>_HTTP`, `CHAINSTACK_<P>_HTTP` | Per-chain URL overrides. `<P>` is the prefix in `internal/provider/config.go`, such as `BSC`, `ARB`, `BASE`, `SONIC` |
| `QUICKNODE_SOLANA_HTTP`, `_WS`, `GETBLOCK_SOLANA_HTTP`, `_WS`, `CHAINSTACK_SOLANA_HTTP` | Solana overrides |
| `QUICKNODE_STREAM_<CHAIN>_ID`, `_TOKEN` | QuickNode Streams; `<CHAIN>` is the chain name in capitals |
| `QUICKNODE_YELLOWSTONE_ENDPOINT`, `QUICKNODE_YELLOWSTONE_TOKEN` | Solana gRPC stream |
| `TONAPI_KEY` | TonAPI |
| `THEGRAPH_API_KEY` | Avalanche subgraph sync |
| `CORS_ALLOWED_ORIGINS` | Comma-separated origins, see above |

The provider manager also has public endpoints built in, used as fallbacks when no key is set.

### Tools

| Variable | Used by |
|---|---|
| `RPC_ARBITRUM`, `DEPLOYER_PRIVATE_KEY`, `FLASH_ARB_CONTRACT_ARBITRUM`, `BOT_BRAIN_ADDRESS` | `cmd/configure_arbitrum_contract` |
| `BOT_WALLET_ADDRESS` | `cmd/liq_bench` |

## Rust bots

Both read their `config.yaml` and a `.env` file; the `start.sh` in each directory also loads the root `.env`.

### neuroarb-avax

Variables: `AVALANCHE_WS_RPC_URL`, `AVALANCHE_HTTP_RPC_URL`, `AVALANCHE_WALLET_PRIVATE_KEY`, `AVALANCHE_FLASH_BOT_ADDRESS`, `AVALANCHE_HONEYPOT_CHECKER_ADDRESS`, `REDIS_URL`, `CLICKHOUSE_PASSWORD`, `POSTGRES_PASSWORD` (named by `postgres.password_env`), `RUST_LOG`.

| Group | Keys |
|---|---|
| `chain` | `chain_id`, `ws_rpc_url`, `http_rpc_url`, `block_time_ms` |
| `executor` | `contract_address`, `wallet_private_key`, `min_profit_usd`, `max_gas_gwei`, `max_slippage_pct`, `phantom_profit_cap_usd`, `max_hops`, `simulation_before_send` |
| `flash` | `balancer_vault`, `aave_v3_pool` |
| `redis` | `url`, `key_prefix`, `flush_interval_ms` |
| `clickhouse` | `url`, `database`, `username`, `password` |
| `postgres` | `host`, `port`, `user`, `password_env`, `database`, `max_connections` |
| `api` | `listen_addr`, `ws_broadcast_buffer` |

Keep the private key in the environment, not in the YAML file.

### neuroarb-sonic

Variables: `SONIC_WALLET_PRIVATE_KEY`, `SONIC_IPC_PATH`, `SONIC_WS_RPC_URL`, `SONIC_HTTP_RPC_URL`, `SONIC_FLASH_BOT_ADDRESS`, `REDIS_URL`, `CLICKHOUSE_PASSWORD`, `POSTGRES_PASSWORD`, `RUST_LOG`; `INTEGRATION` for tests.

Config groups: `chain`, `executor`, `flash`, `mempool`, `scanner`, `blacklist`, `gas`, `redis`, `clickhouse`, `postgres`, `api`, `backrun`, `discovery`, `honeypot_check`. Several keys are parsed but have no effect; they are listed in [RUST.md](RUST.md#limitations).

## Contract scripts

| Scripts | Variables |
|---|---|
| Hardhat (`Contrackt/evm`) | `DEPLOYER_PRIVATE_KEY`, `RPC_ARBITRUM`, `RPC_BSC`, `RPC_BASE`, `RPC_AVALANCHE`, `RPC_SONIC`, `BRAIN_ADDRESS`, `ARBITRUM_FLASH_BOT_ADDRESS`, `FLASH_BOT_ADDRESS` (Base configure script), `OLD_CONTRACT` (Sonic v2 deploy) |
| Foundry fork tests | `LIQUIDATION_BOT_ADDRESS`, `FLASH_BOT_ADDRESS`, `BOT_WALLET_ADDRESS` |
| TON (`Contrackt/ton`) | `TON_MNEMONIC`, `TON_TESTNET_MNEMONIC`, `TON_ENDPOINT`, `TON_API_KEY`, `TON_TESTNET_API_KEY`, `BRAIN_ADDRESS` |

## Python services

The variables of `brain_ml` and `contract_executor` are listed in [BRAIN_ML.md](BRAIN_ML.md).

## Web client

| Variable | Default (development / production build) |
|---|---|
| `VITE_API_URL` | `http://localhost:8080/api/v1` / `/api/v1` |
| `VITE_WS_URL` | `ws://localhost:8080/api/v1/ws` / same host, `/api/v1/ws` |
| `VITE_SONIC_WS_URL` | `ws://localhost:8082/ws` / same host, `/api/sonic/ws` |
| `VITE_APP_NAME` | `NeuroArb` |
| `VITE_VERSION` | `1.0.0` |
| `VITE_SKIP_AUTH` | unset; effective in development only |

A production build ignores URL values containing `localhost`. Details in [FRONTEND.md](FRONTEND.md).

## Helper scripts

| Script | Variables |
|---|---|
| `scripts/withdraw.sh` | wallet keys, `*_FLASH_BOT_ADDRESS`, `*_LIQUIDATION_BOT_ADDRESS`, `BOT_WALLET_ADDRESS` |
| `scripts/migrate.sh` | `CLICKHOUSE_HOST`, `CLICKHOUSE_DATABASE`, `CLICKHOUSE_USER`, `CLICKHOUSE_PASSWORD` |
| `scripts/health.sh` | `API_HOST`, `API_PORT`, `REDIS_URL`, `CLICKHOUSE_HOST` |

## Limitations

- `configs/config.example.yaml` does not load: `api.rate_limit` is written as a map while the code expects an integer. Many other keys in it do not match the structs and would be ignored (for example `min_spread_percent`, `max_slippage_percent`, `notifications.telegram`, `security.honeypot_check`), and it has no `postgres`, `executor` or `liquidation` sections. Start from the minimal file above. `make init` copies the broken example.
- `.env.example` lists variables that no code reads, such as `API_KEYS` and the `*_WALLET_KEY_PATH` entries, and omits many that are read.
- Environment overrides do not work for nested keys of `limits.yaml`.
