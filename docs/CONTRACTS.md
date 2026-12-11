# On-chain programs

All on-chain code is under `Contrackt/` (the directory name is spelled this way in the tree): Solidity contracts for the EVM chains, two FunC contracts for TON, and one Anchor program for Solana. The Solana program is described in [RUST.md](RUST.md#solana-program).

Nothing here was compiled, tested or deployed while this document was written. It describes the source.

## Inventory

| Source | Purpose | Target chains (by deploy script) |
|---|---|---|
| `evm/contracts/ArbitrumFlashBot.sol` | Pool registry, reserve scanner and flash-loan arbitrage | Arbitrum, Base, Avalanche |
| `evm/contracts/sonic/SonicFlashBot.sol` with `SonicFlashBotLib.sol` and `SonicFlashBotDebug.sol` | The same role for Sonic, with more flash sources | Sonic |
| `evm/contracts/BSCFlashArbDirect.sol` | Flash-loan arbitrage without a registry; pool addresses travel in calldata | BSC |
| `evm/contracts/LiquidationBot.sol` | Flash-loan liquidations | BSC, Avalanche |
| `evm/contracts/SonicLiquidationBot.sol` | Liquidations with optional Pyth price updates | Sonic |
| `evm/contracts/SonicLiquidationBot_FeeM.sol` | Liquidations with Silo V2 support | Sonic |
| `evm/contracts/HoneypotChecker.sol` | Buy/sell simulation of a token | Avalanche, Base |
| `evm/contracts/BSCHoneypotChecker.sol` | The same for BSC DEX types | BSC |
| `ton/atomic_swap.fc` | One swap on STON.fi or DeDust | TON |
| `ton/multi_hop.fc` | Chain of 2 to 4 swaps | TON |
| `solana/flash_arb.rs` | Balance snapshot and profit verification | Solana |

## Who calls what

| Contract | Caller | Methods used |
|---|---|---|
| `ArbitrumFlashBot` on Arbitrum and Base | Go `arbitrum_onchain.go`, `base_onchain.go` | `scanReserves`, `simulateRoute`, `executeWithoutCheck` |
| `ArbitrumFlashBot` (CEX-DEX path) | Go `internal/mev/mev_executor.go` | `simulateRoute`, `executeWithCheck` |
| `ArbitrumFlashBot` on Avalanche | Rust `neuroarb-avax` | `getPoolCount`, `getPoolBatch`, `scanReserves`, `simulateRoute`, `executeWithoutCheck` |
| `SonicFlashBot` | Rust `neuroarb-sonic` | `getPoolCount`, `getPoolBatch`, `scanReserves`, `simulateRoute`, `executeWithoutCheck`, `registerPool`, `registerPoolBatch` |
| `BSCFlashArbDirect` | Go `bsc_onchain.go` | `simulateRoute`, `executeWithCheck`, `addV2Factory`, `addV3Factory` |
| Liquidation contracts | Go `liquidation_executor.go` | `executeLiquidation`, `executeLiquidationMultiHop` and the two `...WithPyth` variants |
| Honeypot checkers | Go `internal/security/honeypot_batch_scanner.go`; Rust `neuroarb-avax` | `batchCheck` through `eth_call` with a state override |
| TON contracts | Go `ton_contract.go`; Python `contract_executor/ton/` | opcodes `execute_swap`, `start_route` |
| Solana program | Python `contract_executor/solana/snapshot_manager.py` | `pre_trade_snapshot`, `post_trade_verify` |

The Go code also contains Avalanche and Sonic on-chain executors, but their initialisation is disabled in `internal/app/app.go`; see [ARCHITECTURE.md](ARCHITECTURE.md).

## EVM arbitrage contracts

### Common design

- Roles: `owner` (registry, settings, withdrawals; two-step ownership transfer) and `brain` (may execute trades together with the owner).
- A phase flag blocks reentrancy and rejects flash-loan callbacks outside an execution.
- `pause` / `unpause`, optional `maxGasPrice`, optional `minProfitWei`.
- Routes have 1 to 6 steps and a deadline.
- `executeWithCheck` simulates the route against current reserves and reverts early if the output does not cover principal, fee and `minProfit`. `executeWithoutCheck` skips that simulation. In both cases the flash-loan callback requires `finalAmount >= repayment + minProfit`.

### ArbitrumFlashBot

- Registry of `PoolInfo` (pool, type, two tokens, decimals, fee, active). Pool types: 0 V2, 1 V3, 2 Solidly, 3 Algebra, 4 Liquidity Book; 5 is reserved.
- `ArbParams`: `flashToken`, `flashAmount`, `steps[] {poolIndex, zeroForOne, amountOutMin}`, `minProfit`, `deadline`, `flashSource`.
- Flash sources: 0 Balancer V2 vault, 1 Aave V3 (used only if `aavePool` is set; otherwise the call falls back to Balancer).
- V3 and Algebra swap callbacks are accepted only from a pool that an approved factory reports as its own.

### SonicFlashBot

- Same registry model. `ArbParams` has two more fields, `flashPool` and `flashFeeBps`.
- Flash sources: 0 Balancer-compatible vault (BEETS), 1 Aave V3, 2 V3 pool `flash`, 3 V2 flash swap.
- Adds Ramses-style (`tickSpacing`) callback verification.
- AMM math and swap simulation live in `SonicFlashBotLib`, whose functions are `public`, so the library must be deployed first and linked.
- `SonicFlashBotDebug` declares events emitted at every hop and callback.
- `registerMe` (owner only) registers the contract with Sonic's fee monetisation system.

### BSCFlashArbDirect

- No registry. Each step is `{pool, poolType, zeroForOne, fee, amountOutMin}` with types 0 V2, 1 V3, 2 Solidly, 3 DODO.
- Flash sources: 0 PancakeSwap V3, 1 PancakeSwap V2, 2 DODO V2, 3 BiSwap, 4 Thena, 5 Aave V3.
- The constructor approves the PancakeSwap V3 factory; other factories are added with `addV2Factory` / `addV3Factory`.

## Liquidation contracts

`executeLiquidation` borrows the debt token, liquidates the borrower, sells the received collateral (one V2 or V3 hop) and repays the loan. `executeLiquidationMultiHop` sells through a path of up to four tokens. Profit below `minProfit` reverts the transaction. `pause` may be called by owner or brain; `unpause` and withdrawals are owner only.

| Contract | Protocols | Flash sources |
|---|---|---|
| `LiquidationBot` | Venus and Benqi (Compound forks), Aave V3 | Aave V3, PancakeSwap V3, Aave V2, V2 flash swap |
| `SonicLiquidationBot` | as above | the above plus Balancer-compatible vault; Pyth price update bundled by the `...WithPyth` entry points |
| `SonicLiquidationBotFeeM` | as above plus Silo V2 | the above plus Balancer-compatible vault; no Pyth entry points |

## Honeypot checkers

Stateless contracts meant to be called with `eth_call` and a state override that gives the checker a balance of the base token. `batchCheck` buys and then sells each token through the supplied router and returns `isHoneypot`, `canBuy`, `canSell`, buy and sell tax in basis points, a risk score and a reason. A tax of 10% or more counts as a honeypot. Pool types are V2, V3 and Liquidity Book in `HoneypotChecker`; V2, V3, Solidly and DODO in `BSCHoneypotChecker`, which also reports proxy, mint, burn and access-control flags.

## TON contracts

Both store `owner`, `brain`, counters, a `seqno` for replay protection and the STON.fi pTON wallet and DeDust native vault addresses. The owner can withdraw TON and jettons, change the brain and addresses, transfer ownership in two steps, and drain the contract (`emergency_stop`).

- `atomic_swap.fc` sends one swap message and sets a lock that is cleared by a jetton transfer notification, a bounced message or `force_unlock`.
- `multi_hop.fc` keeps the route state in storage and sends the next swap when the previous output arrives. `abort_route` clears it.

## Build and deploy

EVM (Hardhat, Solidity 0.8.24, optimizer with `runs: 1`, `viaIR`):

```bash
cd Contrackt/evm
npm install
npx hardhat compile
npx hardhat run <script>.js --network <arbitrum|base|bsc|avalanche|sonic>
```

Scripts: `deploy_arbitrum_flash_bot.js`, `deploy_base_flash_bot.js`, `deploy_avalanche_flash_bot.js`, `deploy_sonic_flash_bot_v2.js` (deploys and links the library, then copies the pool registry from a previous deployment), `deploy_sonic_flash_bot.js`, `deploy_bsc_flash_arb_direct.js`, `deploy_liquidation.js`, `deploy_liquidation_sonic.js`, `deploy_liquidation_sonic_feem.js`, `deploy_honeypot_checker.js`, `deploy_bsc_honeypot_checker.js`, `configure_arbitrum_flash_bot.js`, `configure_base_flash_bot.js`, `check_balance.js`. Several deploy scripts write the resulting address into the repository `.env`. Environment variables are listed in [CONFIGURATION.md](CONFIGURATION.md).

TON:

```bash
cd Contrackt/ton
npm install
npx ts-node compile.ts          # writes atomic_swap.boc and multi_hop.boc
npx ts-node deploy_testnet.ts   # or deploy.ts for mainnet
```

`update_addresses.ts` sends `update_addresses` to the testnet deployment.

## Tests

Fork tests for the liquidation contracts and a few on-chain read checks are in `evm/foundry-test`, `evm/foundry-test-bsc` and `evm/foundry-test-avalanche`, each with a `Makefile`. They need an RPC node to fork from. There are no unit tests for the arbitrage contracts, the TON contracts or the Solana program.

## Limitations

- The contracts have not been audited by an independent party, as far as the repository shows.
- `SonicFlashBot` checks profit against the contract's whole balance of the flash token, not against the change caused by the trade. Funds retained on the contract (for example earlier profit) count towards `repayment + minProfit`, so a losing trade can succeed and spend them, and the returned and recorded profit includes them. This also inflates the `eth_call` simulation the Sonic bot relies on.
- `ArbitrumFlashBot`: none of the Arbitrum, Base or Avalanche deploy scripts calls `setAavePool`. Until it is set, a request for the Aave source silently uses Balancer.
- `SonicLiquidationBot` and `SonicLiquidationBotFeeM`: `registerMe` has no access restriction.
- Liquidation contracts verify a V3 swap callback only by the factory address the caller reports about itself; they do not ask the factory whether the pool is its own.
- Pyth bundling and Silo V2 support are in different Sonic liquidation contracts; one deployment cannot have both.
- `deploy_sonic_flash_bot.js` does not link `SonicFlashBotLib`, so it cannot deploy the current `SonicFlashBot`. Use `deploy_sonic_flash_bot_v2.js`.
- Some configure and migration scripts expect addresses of an existing deployment in environment variables (see [CONFIGURATION.md](CONFIGURATION.md)).
- The Go BSC executor also contains code that packs `getPoolCount`, `getPoolBatch` and `scanReserves`; `BSCFlashArbDirect` and its Go ABI do not define them, so those calls fail and other pool sources are used.
- The Go "contract" execution mode and the Python EVM executor target the `SafeFlashArbitrage` contract (`evm/contracts/SafeFlashArbitrage_FreeOnly.sol`, deployed with `evm/deploy_flash.js`). The Python honeypot check targets a `HoneypotScanner` contract whose Solidity source is not part of this tree; only its ABI is.
- The Foundry tests import contracts from a local `src/` directory and `forge-std` from `lib/`; neither is in the tree. Copy the contract from `evm/contracts` and install `forge-std` first.
- TON `multi_hop.fc` does not enforce `min_profit`: the check is an empty branch.
- TON contracts do not verify the sender of a jetton transfer notification. While a route is active, anyone can send a notification (or, when TON is expected, a plain transfer) and drive the next step.
- TON swaps are asynchronous messages. A multi-step route is not atomic: a failed or late step leaves the intermediate asset on the contract.
- TON `atomic_swap.fc` has no profit check, despite sending only one swap of an arbitrage.
