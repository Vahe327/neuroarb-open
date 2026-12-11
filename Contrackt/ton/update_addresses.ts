/**
 * Update pTON wallet and DeDust vault addresses on deployed contracts.
 *
 * Uses op::update_addresses (0x9c0d1e2f) — owner only.
 *
 * Usage: npx ts-node update_addresses.ts
 */

import { TonClient, WalletContractV4, internal, beginCell, Address, toNano } from "@ton/ton";
import { mnemonicToPrivateKey } from "@ton/crypto";
import * as fs from "fs";
import * as path from "path";

// Load .env
const envPath = path.join(__dirname, "..", "..", ".env");
if (fs.existsSync(envPath)) {
    require("dotenv").config({ path: envPath });
}

const OP_UPDATE_ADDRESSES = 0x9c0d1e2f;

// StonFi testnet pTON wallet (CPI Router v2.1.0)
const TESTNET_PTON_WALLET = Address.parse("kQACS30DNoUQ7NfApPvzh7eBmSZ9L4ygJ-lkNWtba8TQT-Px");
// DeDust mainnet vault (not on testnet, but stored for future mainnet use)
const DEDUST_VAULT = Address.parse("EQDa4VOnTYlLvDJ0gZjNYm5PXfSmmtL6Vs6A_CZEtXCNICq_");

async function main() {
    console.log("=".repeat(60));
    console.log("  Update Contract Addresses — TESTNET");
    console.log("=".repeat(60));

    // Load deployment info
    const deployPath = path.join(__dirname, "deployment_testnet.json");
    if (!fs.existsSync(deployPath)) {
        console.error("ERROR: deployment_testnet.json not found. Deploy first.");
        process.exit(1);
    }

    const deployInfo = JSON.parse(fs.readFileSync(deployPath, "utf-8"));
    const atomicAddr = Address.parse(deployInfo.contracts.AtomicSwap.address_raw);
    const multiHopAddr = Address.parse(deployInfo.contracts.MultiHop.address_raw);

    console.log(`  AtomicSwap: ${atomicAddr.toString({ testOnly: true })}`);
    console.log(`  MultiHop:   ${multiHopAddr.toString({ testOnly: true })}`);
    console.log(`  New pTON:   ${TESTNET_PTON_WALLET.toString({ testOnly: true })}`);
    console.log(`  New Vault:  ${DEDUST_VAULT.toString()}`);

    // Wallet
    const mnemonic = process.env.TON_TESTNET_MNEMONIC || process.env.TON_MNEMONIC;
    if (!mnemonic) {
        console.error("ERROR: Set TON_TESTNET_MNEMONIC in .env");
        process.exit(1);
    }

    const words = mnemonic.trim().split(/\s+/);
    const keyPair = await mnemonicToPrivateKey(words);
    const wallet = WalletContractV4.create({ workchain: 0, publicKey: keyPair.publicKey });

    const endpoint = "https://testnet.toncenter.com/api/v2/jsonRPC";
    const client = new TonClient({ endpoint });
    const walletContract = client.open(wallet);

    // Build update_addresses message body
    // op::update_addresses = 0x9c0d1e2f
    // Body: op(32) + query_id(64) + new_pton(MsgAddr) + new_dedust_vault(MsgAddr)
    const body = beginCell()
        .storeUint(OP_UPDATE_ADDRESSES, 32)
        .storeUint(0, 64)  // query_id
        .storeAddress(TESTNET_PTON_WALLET)
        .storeAddress(DEDUST_VAULT)
        .endCell();

    // Send to AtomicSwap
    console.log("\n[1/2] Updating AtomicSwap addresses...");
    await sleep(3000);
    const seqno1 = await retryCall(() => walletContract.getSeqno());
    await sleep(3000);
    await retryCall(() => walletContract.sendTransfer({
        secretKey: keyPair.secretKey,
        seqno: seqno1,
        messages: [
            internal({
                to: atomicAddr,
                value: toNano("0.02"),
                body: body,
                bounce: true,
            }),
        ],
    }));
    console.log("  TX sent.");

    // Wait for seqno
    await waitForSeqno(walletContract, seqno1 + 1);
    console.log("  AtomicSwap updated!");

    // Send to MultiHop
    console.log("\n[2/2] Updating MultiHop addresses...");
    await sleep(3000);
    const seqno2 = await retryCall(() => walletContract.getSeqno());
    await sleep(3000);
    await retryCall(() => walletContract.sendTransfer({
        secretKey: keyPair.secretKey,
        seqno: seqno2,
        messages: [
            internal({
                to: multiHopAddr,
                value: toNano("0.02"),
                body: body,
                bounce: true,
            }),
        ],
    }));
    console.log("  TX sent.");

    await waitForSeqno(walletContract, seqno2 + 1);
    console.log("  MultiHop updated!");

    // Verify
    console.log("\n  Verifying...");
    await sleep(2000);

    try {
        const ptonRes = await retryCall(() => client.runMethod(atomicAddr, "get_pton_wallet"));
        const ptonSlice = ptonRes.stack.readAddress();
        console.log(`  AtomicSwap pTON: ${ptonSlice?.toString({ testOnly: true })}`);

        await sleep(1500);
        const vaultRes = await retryCall(() => client.runMethod(atomicAddr, "get_dedust_vault"));
        const vaultSlice = vaultRes.stack.readAddress();
        console.log(`  AtomicSwap vault: ${vaultSlice?.toString()}`);
    } catch (err) {
        console.warn("  Warning: Could not verify:", err);
    }

    console.log("\n" + "=".repeat(60));
    console.log("  Addresses updated successfully!");
    console.log("=".repeat(60));
}

function sleep(ms: number): Promise<void> {
    return new Promise((r) => setTimeout(r, ms));
}

async function retryCall<T>(fn: () => Promise<T>, maxRetries = 5): Promise<T> {
    for (let i = 0; i < maxRetries; i++) {
        try {
            return await fn();
        } catch (err: any) {
            const is429 = err?.response?.status === 429 || err?.status === 429;
            if (is429 && i < maxRetries - 1) {
                const delay = 2000 * (i + 1);
                console.log(`  Rate limited, waiting ${delay / 1000}s...`);
                await sleep(delay);
                continue;
            }
            throw err;
        }
    }
    throw new Error("retryCall: max retries exceeded");
}

async function waitForSeqno(walletContract: any, expectedSeqno: number, maxWait = 60): Promise<void> {
    const start = Date.now();
    while (Date.now() - start < maxWait * 1000) {
        try {
            const seqno = await walletContract.getSeqno();
            if (seqno >= expectedSeqno) return;
        } catch {
            // retry
        }
        await sleep(3000);
    }
    throw new Error(`Timeout waiting for seqno ${expectedSeqno}`);
}

main().catch(console.error);
