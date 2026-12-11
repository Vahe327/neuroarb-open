# Architecture

NeuroArb is a set of cooperating processes that look for arbitrage and liquidation opportunities on decentralised exchanges and lending protocols, and execute them with flash loans through the project's own contracts.

## Processes

```
                        +---------------------------+
                        |  Web client (React)       |
                        |  neuroarb-client/         |
                        +------+-------------+------+
                REST + WS      |             |  WS + HTTP (/sonic page only)
                               v             |
 +------------------+   +-------------------------------+   |
 | brain_ml (Python)|<--|  Go backend  cmd/neuroarb     |   |
 | gRPC             |   |  :8080 API, :9090 metrics     |   |
 | unix socket,     |   |  scanner, detector, executors,|   |
 | :50051           |   |  liquidations, MEV, keepers   |   |
 +------------------+   +---+--------------+--------+---+   |
                            | WS :8081     | WS :8082       |
                            v              v                |
                  +----------------+  +----------------+    |
                  | neuroarb-avax  |  | neuroarb-sonic |<---+
                  | (Rust)         |  | (Rust)         |
                  +-------+--------+  +-------+--------+
                          |                   |
        +-----------------+-------------------+----------------+
        |  Blockchain nodes and RPC providers, public DEX APIs |
        |  Contracts from Contrackt/                           |
        +------------------------------------------------------+

 Shared storage: PostgreSQL, ClickHouse, Redis
```

The WebSocket links to the Rust bots are opened by the Go backend, which is the client; the bots are the servers. `contract_executor/` (Python) is not part of the running system.

## Which implementation serves which chain

| Chain | Arbitrage | Liquidations | Other | Contract |
|---|---|---|---|---|
| Arbitrum | Go, `ArbitrumOnchainExecutor` | none | CEX-DEX executor (Go) | `ArbitrumFlashBot` |
| Base | Go, `BaseOnchainExecutor` | none | CEX-DEX executor (Go) | `ArbitrumFlashBot` |
| BSC | Go, `BSCOnchainExecutor` with mempool backrun | Go | Beefy keeper | `BSCFlashArbDirect`, `LiquidationBot` |
| Avalanche | Rust, `neuroarb-avax` | Go | Beefy and Yield Yak keepers | `ArbitrumFlashBot`, `LiquidationBot` |
| Sonic | Rust, `neuroarb-sonic` | Go | none | `SonicFlashBot`, `SonicLiquidationBot` |
| TON | Go detection; execution only in `direct` or `contract` mode | none | none | `atomic_swap.fc`, `multi_hop.fc` |
| Solana | price scanning only | none | none | `flash_arb.rs` is not used by Go or Rust |

The table shows what the code wires up. Each part also needs its configuration, wallet and deployed contract before it does anything.

The Go repository still contains full Avalanche and Sonic arbitrage executors (`internal/executor/avalanche_*.go`, `sonic_*.go`). Their creation in `initCoreServices` is switched off with `if false`, so the Rust bots are the only arbitrage implementation for those two chains.

## How the parts connect

| From | To | Channel | Content |
|---|---|---|---|
| Web client | Go | REST `/api/v1`, WebSocket `/api/v1/ws` | Everything the dashboard shows and controls |
| Web client | Sonic bot | WebSocket and HTTP on port 8082 | Live data for the Sonic page |
| Go | Rust bots | WebSocket `ws://localhost:8081/ws`, `:8082/ws` | Bot events, rebroadcast to web clients |
| Go | brain_ml | gRPC over `/tmp/neuroarb_brain.sock` or `localhost:50051` | Swap data and outcomes for training; model statistics |
| Go and Avalanche bot | PostgreSQL | table `token_checks` | Shared honeypot results |
| Go and bots | ClickHouse, Redis | tables and keys | History and cache |

There is no command channel to the Rust bots: the Go API cannot configure them. It can only stop their transactions through the gate file described below; the processes keep running.

## Arbitrage cycle

The Go executors and the Rust bots follow the same outline:

1. Keep a registry of pools, in the contract (`ArbitrumFlashBot`, `SonicFlashBot`) or off chain (BSC).
2. Read reserves in batches and react to pool events, new blocks and, on some chains, pending transactions.
3. Build a graph of circular routes and evaluate those affected by a change.
4. Choose a flash-loan source and size.
5. Simulate with an `eth_call`.
6. Send one transaction that borrows, swaps and repays. The contract reverts it if the minimum profit is not met.

A reverted transaction still costs gas.

## What decides a trade

Decisions are made by thresholds and on-chain simulation. The "brain" in Go and the neural models in `brain_ml` observe, learn and report, but do not currently approve, reject or size any trade. See [BRAIN_ML.md](BRAIN_ML.md#limitations) and [GO_BACKEND.md](GO_BACKEND.md#limitations).

## Trading mode and stop controls

One gate (`internal/txgate`) guards every signature and broadcast of the Go backend. `trading.mode` other than `auto`, pause and emergency stop close it. Details and the list of send paths: [GO_BACKEND.md](GO_BACKEND.md#transaction-gate).

The Go backend publishes the gate to a file that the Rust bots and `contract_executor` check before signing:

| A Go-side stop reaches | It does not reach |
|---|---|
| All Go send paths | Transactions already submitted |
| Rust bots and `contract_executor` run by the same user (or sharing `NEUROARB_TXGATE_FILE`) | Scripts and tools run by hand |
| | Contracts, other holders of the keys, binaries built before the gate |

Consequences: the Rust bots send nothing unless the Go backend is running in `auto` mode with an open gate, and they stop within 10 seconds if it dies. A bot on another machine or under another user without a shared file stays blocked.

Before running anything with a funded key, read [Safety of funds](GO_BACKEND.md#safety-of-funds).

## Further reading

- [GO_BACKEND.md](GO_BACKEND.md): packages, data flow, API, limitations
- [RUST.md](RUST.md): the two bots and the Solana program
- [CONTRACTS.md](CONTRACTS.md): on-chain code
- [BRAIN_ML.md](BRAIN_ML.md): Python services
- [FRONTEND.md](FRONTEND.md): web client
- [CONFIGURATION.md](CONFIGURATION.md): configuration and environment variables
- [ARBITRUM_NODE.md](ARBITRUM_NODE.md): optional local Arbitrum node
