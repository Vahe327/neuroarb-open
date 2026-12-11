/**
 * NeuroArb TON Contract Deployment Script
 *
 * Deploys AtomicSwap and MultiHop contracts to TON blockchain.
 *
 * Prerequisites:
 *   npm install @ton/ton @ton/core @ton/crypto
 *
 * Usage:
 *   npx ts-node deploy.ts
 *
 * Environment variables:
 *   TON_MNEMONIC       - 24-word mnemonic for deployer wallet
 *   BRAIN_ADDRESS      - Brain wallet address (bounceable)
 *   TON_ENDPOINT       - Toncenter API endpoint (default: mainnet)
 *   TON_API_KEY        - Toncenter API key
 */

import { TonClient, WalletContractV4, internal, Cell, beginCell, Address, toNano } from "@ton/ton";
import { mnemonicToPrivateKey } from "@ton/crypto";
import * as fs from "fs";
import * as path from "path";

// StonFi V2 addresses (mainnet)
const STONFI_ROUTER = "EQCqX6RKMKFBvfJfUokC1HEFnOzajS9lC4ppVgMfji_pFRQH";
const STONFI_PTON_WALLET = "EQBnGWMCf3-FZZq1W4IWcWiGAc3PHuZ0_H-7amSFMvDv0LRp";

// DeDust addresses (mainnet)
const DEDUST_NATIVE_VAULT = "EQDa4VOnTYlLvDJ0gZjNYm5PXfSmmtL6Vs6A_CZEtXCNICq_";
const DEDUST_FACTORY = "EQBfBWT7X2BHg9tXAxzhz2aKiNTU1tpt5NsiK0uSDW_YAJ67";

async function main() {
    console.log("=".repeat(60));
    console.log("  NeuroArb TON Contract Deployment");
    console.log("=".repeat(60));

    // Parse mnemonic
    const mnemonic = process.env.TON_MNEMONIC;
    if (!mnemonic) {
        console.error("ERROR: Set TON_MNEMONIC environment variable (24 words)");
        process.exit(1);
    }

    const brainAddress = process.env.BRAIN_ADDRESS;
    if (!brainAddress) {
        console.error("ERROR: Set BRAIN_ADDRESS environment variable");
        process.exit(1);
    }

    // Initialize client
    const endpoint = process.env.TON_ENDPOINT || "https://toncenter.com/api/v2/jsonRPC";
    const apiKey = process.env.TON_API_KEY || "";
    const client = new TonClient({ endpoint, apiKey });

    // Derive wallet
    const keyPair = await mnemonicToPrivateKey(mnemonic.split(" "));
    const wallet = WalletContractV4.create({
        workchain: 0,
        publicKey: keyPair.publicKey,
    });
    const walletContract = client.open(wallet);
    const walletAddress = wallet.address;

    const balance = await client.getBalance(walletAddress);
    console.log(`\n  Deployer: ${walletAddress.toString()}`);
    console.log(`  Balance:  ${Number(balance) / 1e9} TON`);
    console.log(`  Brain:    ${brainAddress}`);

    // Compile contracts (requires func compiler)
    console.log("\n[1/3] Compiling contracts...");
    console.log("  NOTE: You need to compile .fc files with func compiler first:");
    console.log("  func -SPA -o atomic_swap.boc atomic_swap.fc");
    console.log("  func -SPA -o multi_hop.boc multi_hop.fc");

    // Check for pre-compiled BOC files
    const atomicBocPath = path.join(__dirname, "atomic_swap.boc");
    const multiHopBocPath = path.join(__dirname, "multi_hop.boc");

    if (!fs.existsSync(atomicBocPath)) {
        console.error(`\nERROR: Compiled BOC not found: ${atomicBocPath}`);
        console.error("Compile with: func -SPA -o atomic_swap.boc stdlib.fc atomic_swap.fc");
        process.exit(1);
    }

    if (!fs.existsSync(multiHopBocPath)) {
        console.error(`\nERROR: Compiled BOC not found: ${multiHopBocPath}`);
        console.error("Compile with: func -SPA -o multi_hop.boc stdlib.fc multi_hop.fc");
        process.exit(1);
    }

    const atomicCode = Cell.fromBoc(fs.readFileSync(atomicBocPath))[0];
    const multiHopCode = Cell.fromBoc(fs.readFileSync(multiHopBocPath))[0];

    // Build initial data cells
    const ownerAddr = walletAddress;
    const brainAddr = Address.parse(brainAddress);
    const stonfiRouter = Address.parse(STONFI_ROUTER);
    const stonfiPtonWallet = Address.parse(STONFI_PTON_WALLET);
    const dedustVault = Address.parse(DEDUST_NATIVE_VAULT);

    // AtomicSwap initial data — must match load_data() in atomic_swap.fc:
    // owner:MsgAddr brain:MsgAddr is_locked:uint1 total_trades:uint64 total_profit:uint128 total_failed:uint64 seqno:uint32
    // ^Ref: pton_wallet:MsgAddr dedust_native_vault:MsgAddr new_owner_pending:addr_none
    const atomicData = beginCell()
        .storeAddress(ownerAddr)
        .storeAddress(brainAddr)
        .storeUint(0, 1)  // is_locked = false
        .storeUint(0, 64) // total_trades = 0
        .storeUint(0, 128) // total_profit = 0
        .storeUint(0, 64) // total_failed = 0
        .storeUint(0, 32) // seqno = 0
        .storeRef(
            beginCell()
                .storeAddress(stonfiPtonWallet)  // pton_wallet (FunC reads this first)
                .storeAddress(dedustVault)        // dedust_native_vault
                .storeUint(0, 2)                  // new_owner_pending = addr_none
                .endCell()
        )
        .endCell();

    // MultiHop initial data — must match load_data() in multi_hop.fc:
    // owner:MsgAddr brain:MsgAddr total_trades:uint64 total_profit:uint128 total_failed:uint64 seqno:uint32
    // ^Ref: pton_wallet:MsgAddr dedust_native_vault:MsgAddr new_owner_pending:addr_none
    // active_route:Dict (null = storeBit(0))
    // NOTE: FunC reads load_ref() BEFORE load_dict(), so ref comes first!
    const multiHopData = beginCell()
        .storeAddress(ownerAddr)
        .storeAddress(brainAddr)
        .storeUint(0, 64)  // total_trades = 0
        .storeUint(0, 128) // total_profit = 0
        .storeUint(0, 64)  // total_failed = 0
        .storeUint(0, 32)  // seqno = 0
        .storeRef(
            beginCell()
                .storeAddress(stonfiPtonWallet)  // pton_wallet (FunC reads this first)
                .storeAddress(dedustVault)        // dedust_native_vault
                .storeUint(0, 2)                  // new_owner_pending = addr_none
                .endCell()
        )
        .storeBit(0)        // active_route = null dict (AFTER ref!)
        .endCell();

    // Deploy AtomicSwap
    console.log("\n[2/3] Deploying AtomicSwap...");

    const atomicStateInit = { code: atomicCode, data: atomicData };
    const atomicAddress = contractAddress(0, atomicStateInit);
    console.log(`  AtomicSwap address: ${atomicAddress.toString()}`);

    const seqno1 = await walletContract.getSeqno();
    await walletContract.sendTransfer({
        secretKey: keyPair.secretKey,
        seqno: seqno1,
        messages: [
            internal({
                to: atomicAddress,
                value: toNano("0.1"), // Initial balance for gas
                init: atomicStateInit,
                bounce: false,
            }),
        ],
    });

    console.log("  Deploy TX sent. Waiting for confirmation...");
    await waitForDeploy(client, atomicAddress);
    console.log("  AtomicSwap deployed!");

    // Deploy MultiHop
    console.log("\n[3/3] Deploying MultiHop...");

    const multiHopStateInit = { code: multiHopCode, data: multiHopData };
    const multiHopAddress = contractAddress(0, multiHopStateInit);
    console.log(`  MultiHop address: ${multiHopAddress.toString()}`);

    // Wait for seqno to increment
    await new Promise((r) => setTimeout(r, 15000));

    const seqno2 = await walletContract.getSeqno();
    await walletContract.sendTransfer({
        secretKey: keyPair.secretKey,
        seqno: seqno2,
        messages: [
            internal({
                to: multiHopAddress,
                value: toNano("0.2"), // More gas for multi-hop
                init: multiHopStateInit,
                bounce: false,
            }),
        ],
    });

    console.log("  Deploy TX sent. Waiting for confirmation...");
    await waitForDeploy(client, multiHopAddress);
    console.log("  MultiHop deployed!");

    // Save deployment info
    const deployInfo = {
        network: "mainnet",
        deployer: walletAddress.toString(),
        brain: brainAddress,
        timestamp: new Date().toISOString(),
        contracts: {
            AtomicSwap: {
                address: atomicAddress.toString(),
            },
            MultiHop: {
                address: multiHopAddress.toString(),
            },
        },
        external: {
            stonfi_router: STONFI_ROUTER,
            stonfi_pton_wallet: STONFI_PTON_WALLET,
            dedust_native_vault: DEDUST_NATIVE_VAULT,
            dedust_factory: DEDUST_FACTORY,
        },
    };

    fs.writeFileSync(
        path.join(__dirname, "deployment_mainnet.json"),
        JSON.stringify(deployInfo, null, 2)
    );

    // Update main deployments.json
    const mainDeployFile = path.join(__dirname, "..", "deployments.json");
    if (fs.existsSync(mainDeployFile)) {
        const mainConfig = JSON.parse(fs.readFileSync(mainDeployFile, "utf-8"));
        const tonContracts = mainConfig.networks?.ton?.mainnet?.contracts;
        if (tonContracts) {
            tonContracts.AtomicSwap.address = atomicAddress.toString();
            tonContracts.AtomicSwap.deployer = walletAddress.toString();
            tonContracts.MultiHop.address = multiHopAddress.toString();
            tonContracts.MultiHop.deployer = walletAddress.toString();
            mainConfig.updated_at = new Date().toISOString();
            fs.writeFileSync(mainDeployFile, JSON.stringify(mainConfig, null, 2));
            console.log("\n  Updated deployments.json");
        }
    }

    // Summary
    console.log("\n" + "=".repeat(60));
    console.log("  TON DEPLOYMENT SUMMARY");
    console.log("=".repeat(60));
    console.log(`  AtomicSwap: ${atomicAddress.toString()}`);
    console.log(`  MultiHop:   ${multiHopAddress.toString()}`);
    console.log(`  Brain:      ${brainAddress}`);
    console.log("=".repeat(60));
    console.log("\nNext steps:");
    console.log("  1. Fund AtomicSwap with TON for swap operations");
    console.log("  2. Fund MultiHop with TON for multi-hop routes");
    console.log("  3. Test with small amounts first");
}

// Utility: compute contract address from state init
function contractAddress(workchain: number, stateInit: { code: Cell; data: Cell }): Address {
    const stateCell = beginCell()
        .storeBit(0) // split_depth
        .storeBit(0) // special
        .storeBit(1) // code present
        .storeRef(stateInit.code)
        .storeBit(1) // data present
        .storeRef(stateInit.data)
        .storeBit(0) // library
        .endCell();

    const hash = stateCell.hash();
    return new Address(workchain, hash);
}

// Utility: wait for contract to be deployed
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

main().catch(console.error);
