/**
 * NeuroArb TON Contract Deployment — TESTNET
 *
 * Deploys AtomicSwap and MultiHop contracts to TON testnet.
 *
 * Usage:
 *   npx ts-node deploy_testnet.ts
 *
 * Environment (auto-loaded from ../../.env):
 *   TON_TESTNET_MNEMONIC - 24-word mnemonic (testnet wallet)
 */

import { TonClient, WalletContractV4, internal, Cell, beginCell, Address, toNano } from "@ton/ton";
import { mnemonicToPrivateKey } from "@ton/crypto";
import * as fs from "fs";
import * as path from "path";

// Load .env from project root
const envPath = path.join(__dirname, "..", "..", ".env");
if (fs.existsSync(envPath)) {
    require("dotenv").config({ path: envPath });
}

// StonFi V2 testnet addresses (from official docs)
const TESTNET_STONFI_ROUTER = Address.parse("kQALh-JBBIKK7gr0o4AVf9JZnEsFndqO0qTCyT-D-yBsWk0v");
const TESTNET_PTON_WALLET = Address.parse("kQACS30DNoUQ7NfApPvzh7eBmSZ9L4ygJ-lkNWtba8TQT-Px");

// DeDust is NOT deployed on testnet.
// Use mainnet DeDust native vault address — will be ignored on testnet since DeDust pools don't exist.
// On mainnet deployment, deploy.ts already has the correct address.
const TESTNET_DEDUST_VAULT = Address.parse("EQDa4VOnTYlLvDJ0gZjNYm5PXfSmmtL6Vs6A_CZEtXCNICq_");

async function main() {
    console.log("=".repeat(60));
    console.log("  NeuroArb TON Contract Deployment — TESTNET");
    console.log("=".repeat(60));

    // Parse mnemonic
    const mnemonic = process.env.TON_TESTNET_MNEMONIC || process.env.TON_MNEMONIC;
    if (!mnemonic) {
        console.error("ERROR: Set TON_TESTNET_MNEMONIC in .env (24 words)");
        process.exit(1);
    }

    const words = mnemonic.trim().split(/\s+/);
    if (words.length !== 24) {
        console.error(`ERROR: Mnemonic must be 24 words, got ${words.length}`);
        process.exit(1);
    }

    // Initialize testnet client (with API key if available)
    const endpoint = "https://testnet.toncenter.com/api/v2/jsonRPC";
    const apiKey = process.env.TON_TESTNET_API_KEY || "";
    const client = new TonClient({ endpoint, apiKey });

    // Derive wallet
    const keyPair = await mnemonicToPrivateKey(words);
    const wallet = WalletContractV4.create({
        workchain: 0,
        publicKey: keyPair.publicKey,
    });
    const walletContract = client.open(wallet);
    const walletAddress = wallet.address;

    let balance: bigint;
    try {
        balance = await client.getBalance(walletAddress);
    } catch (err) {
        console.error("ERROR: Cannot connect to testnet. Check internet connection.");
        console.error(err);
        process.exit(1);
    }

    const balanceTON = Number(balance) / 1e9;
    console.log(`\n  Network:  TESTNET`);
    console.log(`  Deployer: ${walletAddress.toString({ testOnly: true })}`);
    console.log(`  Balance:  ${balanceTON} TON`);

    if (balanceTON < 0.5) {
        console.error(`\nERROR: Need at least 0.5 TON for deployment. Have: ${balanceTON} TON`);
        console.error("Get testnet TON from: https://t.me/testgiver_ton_bot");
        process.exit(1);
    }

    // Brain = deployer (for testing)
    const brainAddr = walletAddress;
    console.log(`  Brain:    ${brainAddr.toString({ testOnly: true })} (= deployer for testing)`);

    // Rate limit pause (toncenter free = 1 req/sec)
    await sleep(1500);

    // Load compiled BOC files
    console.log("\n[1/3] Loading compiled contracts...");

    const atomicBocPath = path.join(__dirname, "atomic_swap.boc");
    const multiHopBocPath = path.join(__dirname, "multi_hop.boc");

    if (!fs.existsSync(atomicBocPath)) {
        console.error(`ERROR: ${atomicBocPath} not found. Run: npx ts-node compile.ts`);
        process.exit(1);
    }
    if (!fs.existsSync(multiHopBocPath)) {
        console.error(`ERROR: ${multiHopBocPath} not found. Run: npx ts-node compile.ts`);
        process.exit(1);
    }

    const atomicCode = Cell.fromBoc(fs.readFileSync(atomicBocPath))[0];
    const multiHopCode = Cell.fromBoc(fs.readFileSync(multiHopBocPath))[0];
    console.log("  Loaded atomic_swap.boc and multi_hop.boc");

    // Build initial data cells
    const ownerAddr = walletAddress;

    // AtomicSwap data — matches load_data() in atomic_swap.fc
    const atomicData = beginCell()
        .storeAddress(ownerAddr)                // owner
        .storeAddress(brainAddr)                // brain
        .storeUint(0, 1)                        // is_locked = false
        .storeUint(0, 64)                       // total_trades = 0
        .storeUint(0, 128)                      // total_profit = 0
        .storeUint(0, 64)                       // total_failed = 0
        .storeUint(0, 32)                       // seqno = 0
        .storeRef(
            beginCell()
                .storeAddress(TESTNET_PTON_WALLET)    // pton_wallet (StonFi CPI v2.1.0 testnet)
                .storeAddress(TESTNET_DEDUST_VAULT)   // dedust_native_vault (mainnet addr, no testnet)
                .storeUint(0, 2)                      // new_owner_pending = addr_none
                .endCell()
        )
        .endCell();

    // MultiHop data — matches load_data() in multi_hop.fc
    // Order: owner, brain, trades, profit, failed, seqno, ^ref(addresses), dict(active_route)
    const multiHopData = beginCell()
        .storeAddress(ownerAddr)                // owner
        .storeAddress(brainAddr)                // brain
        .storeUint(0, 64)                       // total_trades = 0
        .storeUint(0, 128)                      // total_profit = 0
        .storeUint(0, 64)                       // total_failed = 0
        .storeUint(0, 32)                       // seqno = 0
        .storeRef(                              // ^ref FIRST (before dict!)
            beginCell()
                .storeAddress(TESTNET_PTON_WALLET)    // pton_wallet (StonFi CPI v2.1.0 testnet)
                .storeAddress(TESTNET_DEDUST_VAULT)   // dedust_native_vault (mainnet addr, no testnet)
                .storeUint(0, 2)                      // new_owner_pending = addr_none
                .endCell()
        )
        .storeBit(0)                            // active_route = null dict (AFTER ref!)
        .endCell();

    // Deploy AtomicSwap
    console.log("\n[2/3] Deploying AtomicSwap...");

    const atomicStateInit = { code: atomicCode, data: atomicData };
    const atomicAddress = contractAddress(0, atomicStateInit);
    console.log(`  Address: ${atomicAddress.toString({ testOnly: true })}`);

    const seqno1 = await retryCall(() => walletContract.getSeqno());
    await sleep(1500);
    await walletContract.sendTransfer({
        secretKey: keyPair.secretKey,
        seqno: seqno1,
        messages: [
            internal({
                to: atomicAddress,
                value: toNano("0.15"),  // Initial balance for gas
                init: atomicStateInit,
                bounce: false,
            }),
        ],
    });

    console.log("  TX sent. Waiting for deploy...");
    await waitForDeploy(client, atomicAddress);
    console.log("  AtomicSwap deployed!");

    // Deploy MultiHop
    console.log("\n[3/3] Deploying MultiHop...");

    const multiHopStateInit = { code: multiHopCode, data: multiHopData };
    const multiHopAddress = contractAddress(0, multiHopStateInit);
    console.log(`  Address: ${multiHopAddress.toString({ testOnly: true })}`);

    // Wait for seqno to increment
    console.log("  Waiting for wallet seqno...");
    await waitForSeqno(walletContract, seqno1 + 1);
    await sleep(1500);

    const seqno2 = await retryCall(() => walletContract.getSeqno());
    await sleep(1500);
    await walletContract.sendTransfer({
        secretKey: keyPair.secretKey,
        seqno: seqno2,
        messages: [
            internal({
                to: multiHopAddress,
                value: toNano("0.2"),  // More gas for multi-hop
                init: multiHopStateInit,
                bounce: false,
            }),
        ],
    });

    console.log("  TX sent. Waiting for deploy...");
    await waitForDeploy(client, multiHopAddress);
    console.log("  MultiHop deployed!");

    // Verify contracts — call get methods
    console.log("\n  Verifying contracts...");

    try {
        await sleep(2000);
        const atomicRes = await retryCall(() => client.runMethod(atomicAddress, "get_seqno"));
        const atomicSeqno = atomicRes.stack.readNumber();
        console.log(`  AtomicSwap seqno: ${atomicSeqno} (expected 0)`);

        await sleep(1500);
        const multiRes = await retryCall(() => client.runMethod(multiHopAddress, "get_seqno"));
        const multiSeqno = multiRes.stack.readNumber();
        console.log(`  MultiHop seqno:   ${multiSeqno} (expected 0)`);

        await sleep(1500);
        const lockRes = await retryCall(() => client.runMethod(atomicAddress, "is_locked"));
        const isLocked = lockRes.stack.readNumber();
        console.log(`  AtomicSwap locked: ${isLocked} (expected 0)`);

        await sleep(1500);
        const routeRes = await retryCall(() => client.runMethod(multiHopAddress, "has_active_route"));
        const hasRoute = routeRes.stack.readNumber();
        console.log(`  MultiHop active:   ${hasRoute} (expected 0)`);
    } catch (err) {
        console.warn("  Warning: Could not verify get methods:", err);
    }

    // Save deployment info
    const deployInfo = {
        network: "testnet",
        deployer: walletAddress.toString({ testOnly: true }),
        brain: brainAddr.toString({ testOnly: true }),
        timestamp: new Date().toISOString(),
        contracts: {
            AtomicSwap: {
                address: atomicAddress.toString({ testOnly: true }),
                address_raw: atomicAddress.toRawString(),
            },
            MultiHop: {
                address: multiHopAddress.toString({ testOnly: true }),
                address_raw: multiHopAddress.toRawString(),
            },
        },
        stonfi_router: TESTNET_STONFI_ROUTER.toString({ testOnly: true }),
        stonfi_pton_wallet: TESTNET_PTON_WALLET.toString({ testOnly: true }),
        dedust_native_vault: TESTNET_DEDUST_VAULT.toString(),
        note: "DeDust not on testnet — vault address is mainnet (ignored). StonFi testnet available.",
    };

    const deployPath = path.join(__dirname, "deployment_testnet.json");
    fs.writeFileSync(deployPath, JSON.stringify(deployInfo, null, 2));

    // Summary
    const remainBalance = await client.getBalance(walletAddress);
    console.log("\n" + "=".repeat(60));
    console.log("  TESTNET DEPLOYMENT COMPLETE");
    console.log("=".repeat(60));
    console.log(`  AtomicSwap: ${atomicAddress.toString({ testOnly: true })}`);
    console.log(`  MultiHop:   ${multiHopAddress.toString({ testOnly: true })}`);
    console.log(`  Brain:      ${brainAddr.toString({ testOnly: true })}`);
    console.log(`  Remaining:  ${Number(remainBalance) / 1e9} TON`);
    console.log("=".repeat(60));
    console.log(`\n  Saved to: ${deployPath}`);
    console.log("\nNext steps:");
    console.log("  1. Fund contracts with testnet TON for swap testing");
    console.log("  2. Update pton_wallet and dedust_vault addresses if StonFi/DeDust are on testnet");
    console.log("  3. Test execute_swap and start_route operations");
}

// Compute contract address from state init
function contractAddress(workchain: number, stateInit: { code: Cell; data: Cell }): Address {
    const stateCell = beginCell()
        .storeBit(0)  // split_depth
        .storeBit(0)  // special
        .storeBit(1)  // code present
        .storeRef(stateInit.code)
        .storeBit(1)  // data present
        .storeRef(stateInit.data)
        .storeBit(0)  // library
        .endCell();

    const hash = stateCell.hash();
    return new Address(workchain, hash);
}

// Wait for contract deployment
async function waitForDeploy(client: TonClient, address: Address, maxWait = 120): Promise<void> {
    const start = Date.now();
    while (Date.now() - start < maxWait * 1000) {
        try {
            const state = await client.getContractState(address);
            if (state.state === "active") return;
        } catch {
            // Not deployed yet
        }
        await new Promise((r) => setTimeout(r, 5000));
    }
    throw new Error(`Timeout waiting for deploy: ${address.toString()}`);
}

// Wait for wallet seqno to reach expected value
async function waitForSeqno(walletContract: any, expectedSeqno: number, maxWait = 60): Promise<void> {
    const start = Date.now();
    while (Date.now() - start < maxWait * 1000) {
        try {
            const seqno = await walletContract.getSeqno();
            if (seqno >= expectedSeqno) return;
        } catch {
            // Retry
        }
        await new Promise((r) => setTimeout(r, 3000));
    }
    throw new Error(`Timeout waiting for seqno ${expectedSeqno}`);
}

// Sleep utility
function sleep(ms: number): Promise<void> {
    return new Promise((r) => setTimeout(r, ms));
}

// Retry with exponential backoff (handles 429 rate limit)
async function retryCall<T>(fn: () => Promise<T>, maxRetries = 5): Promise<T> {
    for (let i = 0; i < maxRetries; i++) {
        try {
            return await fn();
        } catch (err: any) {
            const is429 = err?.response?.status === 429 || err?.status === 429;
            if (is429 && i < maxRetries - 1) {
                const delay = 2000 * (i + 1); // 2s, 4s, 6s, 8s
                console.log(`  Rate limited, waiting ${delay / 1000}s...`);
                await sleep(delay);
                continue;
            }
            throw err;
        }
    }
    throw new Error("retryCall: max retries exceeded");
}

main().catch(console.error);
