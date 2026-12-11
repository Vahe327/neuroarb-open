# NeuroArb

Flash-loan arbitrage and liquidation bot for decentralised exchanges, with a Go backend, two Rust bots, its own smart contracts, a Python ML service and a React dashboard.

> **Warning:** this is not a finished bot that is safe to run with money. Try it on testnets or a local fork first, with throwaway keys. There is no promise of profit.

## A note from the author

I built this project, but I haven't finished it. It's not that it can't be done. I simply don't have time to take it further because of other projects.

A lot of the hard work is already here: pool discovery and route graphs for several chains, off-chain AMM math, flash-loan contracts, two fast Rust bots, a liquidation monitor, an API and a dashboard. What's missing is mostly wiring, safety and cleanup, and each item below is a self-contained piece of work.

If you can carry it to the finish line, I'd be grateful. Send a pull request, or open an issue and let me know.

## What is in the repository

| Part | Location | State |
|---|---|---|
| Go backend: scanner, detector, API | `cmd/`, `internal/`, `pkg/` | In use |
| Arbitrage executors for Arbitrum, Base and BSC | `internal/executor` | Wired in; need `executor.mode: onchain`, a deployed contract and a key |
| Liquidations on BSC, Avalanche and Sonic | `internal/executor/liquidation_*.go` | Wired in; need configuration, a contract and a key |
| CEX-DEX executor and harvest keepers | `internal/mev`, `internal/executor/keeper` | Optional, off unless enabled |
| Avalanche arbitrage bot | `neuroarb-avax/` | The arbitrage implementation for Avalanche |
| Sonic arbitrage bot | `neuroarb-sonic/` | The arbitrage implementation for Sonic |
| Go executors for Avalanche and Sonic | `internal/executor/avalanche_*.go`, `sonic_*.go` | Switched off in code, replaced by the Rust bots |
| Smart contracts (Solidity, FunC) | `Contrackt/evm`, `Contrackt/ton` | Source and deploy scripts; no independent audit |
| Solana program | `Contrackt/solana` | Not used by any running component; no build layout |
| ML service | `brain_ml/` | Runs and trains, but its output affects no trade |
| Python executor | `contract_executor/` | Not started by anything; cannot trade |
| Web dashboard | `neuroarb-client/` | In use, with known mismatches against the API |

"In use" and "wired in" describe what the code starts. They are not a claim that a component is profitable or has been verified on a live network. The Go module builds and `go vet` is clean; see [docs/GO_BACKEND.md](docs/GO_BACKEND.md#tests) for what was tested.

## Architecture

```
                Web client (React)
                 |            |
        REST + WS|            | Sonic page: direct WS
                 v            |
 brain_ml <--- Go backend     |
  (gRPC)       |        |     |
               | WS     | WS  |
               v        v     v
        neuroarb-avax  neuroarb-sonic
               |        |
     RPC nodes, DEXes, lending protocols, contracts in Contrackt/

     Storage: PostgreSQL, ClickHouse, Redis
```

Details and the chain-by-chain table are in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Quick start

These steps bring up the backend and dashboard with no chains enabled and no trading.

**You need:** Go 1.24, Python 3 with `venv`, Node.js with npm, PostgreSQL, Redis and ClickHouse. Rust is needed only for the two bots.

1. Create the configuration.

   ```bash
   cp .env.example .env          # set JWT_SECRET and database passwords
   mkdir -p logs data
   ```

   Save the [minimal configuration](docs/CONFIGURATION.md#minimal-go-configuration) as `configs/config.yaml`. Do not use `configs/config.example.yaml` or `make init`: the example file currently fails to load. Create the PostgreSQL database and the ClickHouse database named in the file.

2. Install the ML service (optional; the backend runs without it).

   ```bash
   python3 -m venv brain_ml/venv
   brain_ml/venv/bin/pip install -r brain_ml/requirements.txt \
       --extra-index-url https://download.pytorch.org/whl/cpu
   ```

   See [docs/BRAIN_ML.md](docs/BRAIN_ML.md#running) for a version note about `protobuf` and `grpcio`.

3. Start the ML service and the backend.

   ```bash
   ./start.sh            # start | stop | restart | status | logs
   ```

   The script kills (`kill -9`) any running process named `neuroarb` or matching `brain_ml`, then vets, builds and starts. To run the backend alone: `make run`.

4. Create a user (the dashboard has no registration form).

   ```bash
   curl -X POST http://localhost:8080/api/v1/auth/register \
     -H "Content-Type: application/json" \
     -d '{"email":"you@example.com","password":"<password>","confirmPassword":"<password>"}'
   ```

   This works only while there are no users: the first account becomes the owner and registration then closes. Until then anyone who can reach the API can claim it, so keep it on localhost.

5. Start the dashboard on port 3000.

   ```bash
   cd neuroarb-client
   cp .env.example .env
   npm install
   npm run dev
   ```

**Rust bots** need a running node, the databases and a deployed contract:

```bash
cd neuroarb-sonic     # or neuroarb-avax
./start.sh
```

They send transactions only with a wallet key and while the Go backend publishes an open transaction gate (`trading.mode: auto`, not paused). See [docs/RUST.md](docs/RUST.md). Contract build and deployment is covered in [docs/CONTRACTS.md](docs/CONTRACTS.md).

## Before you use a real key

- Transactions are signed and sent only with `trading.mode: auto` and no pause or emergency stop. This covers the Go backend, and through a local gate file the Rust bots and `contract_executor`. It does not cover scripts run by hand, and cannot recall what is already submitted. See [the transaction gate](docs/GO_BACKEND.md#transaction-gate).
- Set `NEUROARB_ENCRYPTION_KEY` before saving wallets through the API. The trading keys in `.env` remain plaintext.
- If you ran an earlier version, treat the keys it stored as exposed, move the funds, and check the user list.
- In `auto` mode, starting an on-chain executor or the Sonic bot's pool discovery spends gas by registering pools.

The full lists are in the "Limitations" section of each document.

## Where help is needed

Roughly in order of importance.

| Task | Where | How to start |
|---|---|---|
| **Harden the stop controls.** A stop can cut a multi-transaction trade in half, and manual scripts are outside the gate. | `internal/txgate`, `internal/executor` | Make multi-step trades check the gate before the first step and define how to unwind |
| **Finish securing the API.** `/brain` routes have no auth, non-owner accounts see most data and `pprof`, no key export or passphrase rotation, no second confirmation for withdrawals. | `internal/api/server.go`, `internal/keyvault` | Start with auth on the `/brain` routes |
| **Fix the contract issues.** Sonic profit check uses the whole balance; TON contracts trust any transfer notification and `multi_hop` ignores `min_profit`. | `Contrackt/evm/contracts/sonic/SonicFlashBot.sol`, `Contrackt/ton/*.fc` | Compare balances before and after the trade; write fork tests first |
| **Reconnect the safety checks and the models.** Hard limits, simulation and ML evaluation are built but never called. | `internal/detector/detector.go` (`EvaluateWithBrain`), `internal/app/app.go` (`NewExecutionLoop` gets a nil ML client), `brain_ml/server.py` (`EvaluateOpportunityV2` raises `TypeError`) | Create the ML client before the execution loop, then call the stored evaluator |
| **Make setup work out of the box.** | `configs/config.example.yaml`, `scripts/start.sh` (calls subcommands that do not exist), `make create-key`, `deploy/brain_ml.service` | Start with the minimal configuration and check it with `-validate` |
| **Fix the dashboard and API mismatches.** For example, successful trades are reported as failed and sessions break on reload. | `neuroarb-client/src`, `internal/api` | Follow [docs/FRONTEND.md](docs/FRONTEND.md#limitations) item by item |
| **Fix bot bugs.** ClickHouse inserts and token blacklisting on Avalanche; missing safety limits on the Sonic fast path. | `neuroarb-avax/src`, `neuroarb-sonic/src` | See [docs/RUST.md](docs/RUST.md#limitations) |
| **Tests.** Almost none for the Avalanche bot and the Python code (only the transaction gate), none for the arbitrage contracts. | everywhere | Foundry fork tests for the arbitrage contracts are a good first step |

## How to contribute

1. Fork the repository.
2. Create a branch and make one focused change.
3. Run the checks for the part you touched (`go vet ./...` and `go test ./...`, `cargo test`, `npm run type-check`). Some Go and Rust integration tests need network access. The unit tests of the Sonic bot currently do not compile (`src/graph/evaluator.rs` lacks a `PoolType` import).
4. Open a pull request that says what you changed and how you checked it.

For questions, ideas or bugs, open an issue. Never include private keys or RPC credentials in issues or pull requests.

Contributions are accepted under the Apache License 2.0, the same license as the project.

## Documentation

| Document | Content |
|---|---|
| [Architecture](docs/ARCHITECTURE.md) | How the parts fit together, which code serves which chain |
| [Go backend](docs/GO_BACKEND.md) | Packages, data flow, API, tests, limitations |
| [Rust](docs/RUST.md) | Avalanche and Sonic bots, Solana program |
| [Contracts](docs/CONTRACTS.md) | Solidity and TON contracts |
| [Python services](docs/BRAIN_ML.md) | `brain_ml` and `contract_executor` |
| [Web client](docs/FRONTEND.md) | Pages, state, API usage |
| [Configuration](docs/CONFIGURATION.md) | Configuration keys and environment variables |
| [Arbitrum node](docs/ARBITRUM_NODE.md) | Optional local node |

## License

NeuroArb is open source under the [Apache License 2.0](LICENSE). You can use, modify and distribute it, including commercially, as long as you keep the license and the [NOTICE](NOTICE) file with its attribution. The software comes without warranty.

Copyright 2026 Vahe327
