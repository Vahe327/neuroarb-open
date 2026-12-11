# Running against your own Arbitrum node

This is an optional operations note. The backend works with any Arbitrum RPC endpoint; a local Nitro node only lowers latency. Image versions, snapshot locations and hardware needs change over time, so check the official Arbitrum documentation before following the commands.

## Why the sequencer matters

Arbitrum has a single sequencer that orders transactions, and there is no public mempool. For arbitrage, the time it takes a transaction to reach the sequencer is therefore important. The backend can submit transactions directly to it: when `chains.arbitrum.rpc.sequencer_url` is set, `EVMClient.SendTransaction` tries the sequencer first and falls back to the normal RPC connection.

## Requirements

- A full (pruned) node is enough; an archive node is not needed.
- Several terabytes of fast SSD storage with room to grow, and at least 16 GB of RAM (32 GB is more comfortable).
- An Ethereum L1 RPC endpoint, which Nitro needs for verification.

## Start the node

Download and unpack a pruned snapshot as described in the Arbitrum documentation, then run Nitro, for example with Docker Compose. Keep the RPC ports bound to localhost.

```yaml
services:
  arbitrum-nitro:
    image: offchainlabs/nitro-node:<current-version>
    restart: unless-stopped
    ports:
      - "127.0.0.1:8547:8547"   # HTTP RPC
      - "127.0.0.1:8548:8548"   # WebSocket
    volumes:
      - ./db:/home/user/.arbitrum
    command:
      - --parent-chain.connection.url=${L1_ENDPOINT}
      - --chain.id=42161
      - --http.addr=0.0.0.0
      - --http.port=8547
      - --http.api=net,web3,eth,txpool
      - --ws.addr=0.0.0.0
      - --ws.port=8548
      - --ws.api=net,web3,eth
      - --node.feed.input.url=wss://arb1.arbitrum.io/feed
```

Check that it has caught up (the result is `false` when synchronised):

```bash
curl -s http://localhost:8547 -X POST -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","method":"eth_syncing","params":[],"id":1}'
```

## Point the backend at it

In `configs/config.yaml`:

```yaml
chains:
  arbitrum:
    enabled: true
    chain_id: 42161
    rpc:
      primary: "http://localhost:8547"
      ws_primary: "ws://localhost:8548"
      backup:
        - "https://arb1.arbitrum.io/rpc"
      sequencer_url: "https://arb1-sequencer.arbitrum.io/rpc"
```

One catch: for Arbitrum, the provider manager's client takes precedence over this section, and the provider manager has built-in public endpoints even when no provider key is set. The `rpc` URLs above are used only if Arbitrum is left out of that manager, by listing other chains in `providers.only_evm_chains`:

```yaml
providers:
  only_evm_chains: ["bsc"]
```
