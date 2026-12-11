/**
 * SonicFlashBot V2 Deployment — with SonicFlashBotLib library
 *
 * 3-step deploy:
 *   1. Deploy SonicFlashBotLib (library)
 *   2. Deploy SonicFlashBot (linked to library)
 *   3. Configure: setBrain, setAavePool, addV3Factory, registerMe
 *   4. Migrate pools from old contract → registerPoolBatch on new
 *
 * Usage:
 *   npx hardhat run deploy_sonic_flash_bot_v2.js --network sonic
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY  — deployer private key
 *   RPC_SONIC             — RPC URL (default: http://127.0.0.1:18545)
 *   BRAIN_ADDRESS         — (optional) brain wallet for setBrain()
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

// Old contract (source for pool migration)
const OLD_CONTRACT = process.env.OLD_CONTRACT;

// Addresses
const BEETS_VAULT = "0xBA12222222228d8Ba445958a75a0704d566BF2C8";
const AAVE_V3_POOL = "0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3";
const WRAPPED_SONIC = "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38";

const SONIC_V3_FACTORIES = [
  { name: "SpookySwap V3",    factory: "0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad" },
  { name: "Shadow CL",        factory: "0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7" },
  { name: "SwapX (Algebra)",   factory: "0x8121a3F8c4176E9765deEa0B95FA2BDfD3016794" },
  { name: "SushiSwap V3",     factory: "0x46B3fDF7b5CDe91Ac049936bF0bDb12c5d22202e" },
];

async function main() {
  if (network.name !== "sonic") {
    throw new Error(`This script is for Sonic only. Got: ${network.name}`);
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);
  const brainAddress = process.env.BRAIN_ADDRESS || deployer.address;

  console.log("=".repeat(60));
  console.log("  SonicFlashBot V2 Deployment (with Library)");
  console.log("=".repeat(60));
  console.log(`  Network:    ${network.name} (Chain ID: ${chainId})`);
  console.log(`  Deployer:   ${deployer.address}`);
  console.log(`  Balance:    ${ethers.formatEther(balance)} S`);
  console.log(`  Brain:      ${brainAddress}`);
  console.log(`  Old contract: ${OLD_CONTRACT}`);
  console.log("=".repeat(60));
  console.log("");

  if (balance < ethers.parseEther("2.0")) {
    throw new Error("Need >= 2.0 S for library + contract deployment + pool migration");
  }

  // STEP 1: Deploy SonicFlashBotLib
  console.log("[1/7] Deploying SonicFlashBotLib...");
  const LibFactory = await ethers.getContractFactory("SonicFlashBotLib");
  const lib = await LibFactory.deploy();
  await lib.waitForDeployment();
  const libAddress = await lib.getAddress();
  console.log(`  SonicFlashBotLib: ${libAddress}`);
  console.log(`  TX: ${lib.deploymentTransaction().hash}`);

  // STEP 2: Deploy SonicFlashBot (linked to library)
  console.log("\n[2/7] Deploying SonicFlashBot (linked to library)...");

  // Get the contract factory with library linking
  const BotFactory = await ethers.getContractFactory("SonicFlashBot", {
    libraries: {
      "contracts/sonic/SonicFlashBotLib.sol:SonicFlashBotLib": libAddress,
    },
  });
  const bot = await BotFactory.deploy(BEETS_VAULT, brainAddress);
  await bot.waitForDeployment();
  const botAddress = await bot.getAddress();
  console.log(`  SonicFlashBot: ${botAddress}`);
  console.log(`  TX: ${bot.deploymentTransaction().hash}`);

  // STEP 3: Configure contract
  console.log("\n[3/7] Configuring contract...");

  // Aave V3
  let tx = await bot.setAavePool(AAVE_V3_POOL);
  await tx.wait();
  console.log(`  - Aave V3 Pool: ${AAVE_V3_POOL}`);

  // Min profit = 0 (backend controls)
  tx = await bot.setMinProfitWei(0);
  await tx.wait();
  console.log("  - MinProfitWei: 0");

  // Max gas price = 200 gwei
  tx = await bot.setMaxGasPrice(ethers.parseUnits("200", "gwei"));
  await tx.wait();
  console.log("  - MaxGasPrice: 200 gwei");

  // STEP 4: Register V3 factories
  console.log("\n[4/7] Registering V3 factories...");
  for (const f of SONIC_V3_FACTORIES) {
    try {
      tx = await bot.addV3Factory(f.factory);
      await tx.wait();
      console.log(`  - ${f.name}: ${f.factory} ✓`);
    } catch (err) {
      console.log(`  - ${f.name}: FAILED (${err.message})`);
    }
  }

  // STEP 5: Register FeeM
  console.log("\n[5/7] Registering FeeM (90% gas refund)...");
  try {
    tx = await bot.registerMe();
    await tx.wait();
    console.log("  - FeeM: registered ✓");
  } catch (err) {
    console.log(`  - FeeM: FAILED (${err.message}) — can retry later`);
  }

  // STEP 6: Migrate pools from old contract
  console.log("\n[6/7] Migrating pools from old contract...");

  // Connect to old contract (same ABI for getPoolCount/getPoolBatch)
  const oldBot = await ethers.getContractAt("SonicFlashBot", OLD_CONTRACT);

  let poolCount;
  try {
    poolCount = await oldBot.getPoolCount();
    console.log(`  Old contract has ${poolCount} pools`);
  } catch (err) {
    console.log(`  ERROR reading old contract: ${err.message}`);
    console.log("  Skipping pool migration — register pools manually");
    poolCount = 0n;
  }

  if (poolCount > 0n) {
    const BATCH_SIZE = 100;
    const total = Number(poolCount);
    let migrated = 0;
    let skipped = 0;

    for (let offset = 0; offset < total; offset += BATCH_SIZE) {
      const count = Math.min(BATCH_SIZE, total - offset);
      const indices = Array.from({ length: count }, (_, i) => offset + i);

      // Read pools from old contract
      let oldPools;
      try {
        oldPools = await oldBot.getPoolBatch(indices);
      } catch (err) {
        console.log(`  ERROR reading batch ${offset}-${offset + count}: ${err.message}`);
        continue;
      }

      // Filter valid pools (non-zero address)
      const validPools = [];
      for (const p of oldPools) {
        if (p.pool !== ethers.ZeroAddress && p.token0 !== ethers.ZeroAddress) {
          validPools.push({
            pool: p.pool,
            poolType: p.poolType,
            token0: p.token0,
            token1: p.token1,
            decimals0: p.decimals0,
            decimals1: p.decimals1,
            fee: p.fee,
            active: p.active,
          });
        } else {
          skipped++;
        }
      }

      if (validPools.length === 0) continue;

      // Register batch on new contract (max 200 per tx)
      try {
        tx = await bot.registerPoolBatch(validPools);
        await tx.wait();
        migrated += validPools.length;
        process.stdout.write(`\r  Migrated: ${migrated}/${total} (skipped: ${skipped})`);
      } catch (err) {
        console.log(`\n  ERROR registering batch ${offset}: ${err.message}`);
        // Try one by one
        for (const pool of validPools) {
          try {
            tx = await bot.registerPool(pool);
            await tx.wait();
            migrated++;
          } catch (err2) {
            skipped++;
          }
        }
        process.stdout.write(`\r  Migrated: ${migrated}/${total} (skipped: ${skipped})`);
      }
    }
    console.log(`\n  Pool migration complete: ${migrated} migrated, ${skipped} skipped`);
  }

  // STEP 7: Verify & save
  console.log("\n[7/7] Verifying deployment...");

  const newPoolCount = await bot.getPoolCount();
  const onChainBrain = await bot.brain();
  const onChainVault = await bot.balancerVault();
  const onChainAave = await bot.aavePool();
  const onChainOwner = await bot.owner();

  console.log(`  Owner:          ${onChainOwner}`);
  console.log(`  Brain:          ${onChainBrain}`);
  console.log(`  Balancer Vault: ${onChainVault}`);
  console.log(`  Aave Pool:      ${onChainAave}`);
  console.log(`  Pool count:     ${newPoolCount}`);

  // Save deployment info
  const deployInfo = {
    version: "v2",
    contract: "SonicFlashBot",
    library: { name: "SonicFlashBotLib", address: libAddress },
    network: network.name,
    chainId: Number(chainId),
    deployer: deployer.address,
    brain: brainAddress,
    address: botAddress,
    oldContract: OLD_CONTRACT,
    poolsMigrated: Number(newPoolCount),
    tx: bot.deploymentTransaction().hash,
    flashLoanSources: {
      beets: { address: BEETS_VAULT, fee: "0%", flashSource: 0 },
      aaveV3: { address: AAVE_V3_POOL, fee: "0.05%", flashSource: 1 },
    },
    v3Factories: SONIC_V3_FACTORIES.map(f => f.factory),
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir);
  const deployFile = path.join(deployDir, `SonicFlashBot_v2_sonic_${Number(chainId)}.json`);
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved: ${deployFile}`);

  // Update Rust bot config
  const rustConfig = path.join(__dirname, "../../neuroarb-sonic/config.yaml");
  if (fs.existsSync(rustConfig)) {
    let yaml = fs.readFileSync(rustConfig, "utf-8");
    yaml = yaml.replace(
      /contract_address:\s*"[a-fA-FxX0-9]*"/,
      `contract_address: "${botAddress}"`
    );
    fs.writeFileSync(rustConfig, yaml);
    console.log(`  Updated Rust config: ${rustConfig}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  Library:     ${libAddress}`);
  console.log(`  Contract:    ${botAddress}`);
  console.log(`  Pools:       ${newPoolCount}`);
  console.log(`  Brain:       ${brainAddress}`);
  console.log("");
  console.log("  Next:");
  console.log("  1. Rebuild Rust bot:  cd neuroarb-sonic && cargo build --release");
  console.log("  2. Restart Rust bot:  ./start.sh restart");
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
