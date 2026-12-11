/**
 * NeuroArb BaseFlashBot Deployment
 *
 * Deploys ArbitrumFlashBot on Base chain (same contract, different config).
 * Base L2: OP Stack, 2s blocks, Flashblocks 200ms, FCFS ordering, no mempool.
 *
 * Usage:
 *   npx hardhat run deploy_base_flash_bot.js --network base
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY  — deployer private key
 *   RPC_BASE              — RPC URL (QuickNode / Alchemy)
 *   BRAIN_ADDRESS         — (optional) brain wallet for setBrain()
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

const BALANCER_V2_VAULT = "0xBA12222222228d8Ba445958a75a0704d566BF2C8";

// Base V3 factory addresses for addV3Factory registration
const BASE_V3_FACTORIES = [
  {
    name: "UniswapV3",
    factory: "0x33128a8fC17869897dcE68Ed026d694621f6FDfD",
  },
  {
    name: "PancakeSwapV3",
    factory: "0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865",
  },
  {
    name: "Aerodrome Slipstream",
    factory: "0xeC8E5342B19977B4eF8892e02D8DAEcfa1315831",
  },
  {
    name: "SushiSwapV3",
    factory: "0xc35DADB65012eC5796536bD9864eD8773aBc74C4",
  },
];

async function main() {
  if (network.name !== "base") {
    throw new Error(`This script is for Base only. Got: ${network.name}`);
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  BaseFlashBot Deployment (ArbitrumFlashBot on Base)");
  console.log("=".repeat(60));
  console.log(`  Network:  ${network.name} (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} ETH`);
  console.log("=".repeat(60));

  // Minimum 0.005 ETH for deployment
  if (balance < ethers.parseEther("0.005")) {
    throw new Error("Insufficient balance for deployment (need >= 0.005 ETH)");
  }

  // 1. Deploy ArbitrumFlashBot on Base
  console.log("\n[1/5] Deploying ArbitrumFlashBot on Base...");
  const brainAddress = process.env.BRAIN_ADDRESS || deployer.address;
  console.log(`  Brain address: ${brainAddress}`);

  const ArbitrumFlashBot = await ethers.getContractFactory("ArbitrumFlashBot");
  const flashBot = await ArbitrumFlashBot.deploy(BALANCER_V2_VAULT, brainAddress);
  await flashBot.waitForDeployment();
  const fbAddress = await flashBot.getAddress();
  console.log(`  ArbitrumFlashBot deployed at: ${fbAddress}`);
  console.log(`  TX: ${flashBot.deploymentTransaction().hash}`);

  // 2. Configure min profit and gas price
  console.log("\n[2/5] Configuring min profit and gas price...");

  // Set min profit: 0.0002 ETH (~$0.50 at $2500/ETH)
  let tx = await flashBot.setMinProfitWei(ethers.parseEther("0.0002"));
  await tx.wait();
  console.log("  - MinProfitWei set to 0.0002 ETH");

  // Set max gas price: 5 gwei (Base L2 has very low gas)
  tx = await flashBot.setMaxGasPrice(ethers.parseUnits("5", "gwei"));
  await tx.wait();
  console.log("  - MaxGasPrice set to 5 gwei");

  // 3. Register V3 factories
  console.log("\n[3/5] Registering V3 factories...");

  for (const factory of BASE_V3_FACTORIES) {
    try {
      tx = await flashBot.addV3Factory(factory.factory);
      await tx.wait();
      console.log(`  - ${factory.name}: ${factory.factory} (registered)`);
    } catch (err) {
      console.log(`  - ${factory.name}: ${factory.factory} (FAILED: ${err.message})`);
    }
  }

  // 4. Set brain address
  console.log("\n[4/5] Setting brain address...");
  if (brainAddress.toLowerCase() !== deployer.address.toLowerCase()) {
    tx = await flashBot.setBrain(brainAddress);
    await tx.wait();
    console.log(`  - Brain set to: ${brainAddress}`);
  } else {
    console.log(`  - Brain is deployer (already set in constructor)`);
  }

  // 5. Save deployment info
  console.log("\n[5/5] Saving deployment info...");

  const deployInfo = {
    contract: "ArbitrumFlashBot",
    deployedAs: "BaseFlashBot",
    network: network.name,
    chainId: Number(chainId),
    deployer: deployer.address,
    brain: brainAddress,
    address: fbAddress,
    tx: flashBot.deploymentTransaction().hash,
    balancerVault: BALANCER_V2_VAULT,
    v3Factories: BASE_V3_FACTORIES.map((f) => ({
      name: f.name,
      address: f.factory,
    })),
    config: {
      minProfitWei: "200000000000000",
      maxGasPrice: "5000000000",
    },
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir);
  const deployFile = path.join(deployDir, `BaseFlashBot_${Number(chainId)}.json`);
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  // Update .env
  const botEnvPath = path.join(__dirname, "..", "..", ".env");
  if (fs.existsSync(botEnvPath)) {
    let envContent = fs.readFileSync(botEnvPath, "utf-8");
    const envKey = "BASE_FLASH_BOT_ADDRESS";
    const regex = new RegExp(`^${envKey}=.*$`, "m");
    if (regex.test(envContent)) {
      envContent = envContent.replace(regex, `${envKey}=${fbAddress}`);
    } else {
      envContent += `\n${envKey}=${fbAddress}\n`;
    }
    fs.writeFileSync(botEnvPath, envContent);
    console.log(`  Updated .env: ${envKey}=${fbAddress}`);
  }

  // 6. Verify contract on Basescan ()
  console.log("\n[6/6] Verifying contract on Basescan...");
  try {
    // Wait for propagation — block explorers need a few confirmations
    console.log("  Waiting 30s for block explorer to index the contract...");
    await new Promise((resolve) => setTimeout(resolve, 30000));

    await hre.run("verify:verify", {
      address: fbAddress,
      constructorArguments: [BALANCER_V2_VAULT, brainAddress],
    });
    console.log(`  Contract verified on Basescan: https://basescan.org/address/${fbAddress}#code`);
  } catch (verifyErr) {
    if (verifyErr.message.includes("Already Verified")) {
      console.log("  Contract already verified on Basescan.");
    } else {
      console.error("  Verification failed (non-fatal):", verifyErr.message);
      console.log("  You can verify manually:");
      console.log(`    npx hardhat verify --network base ${fbAddress} ${BALANCER_V2_VAULT} ${brainAddress}`);
    }
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  BaseFlashBot:       ${fbAddress}`);
  console.log(`  Balancer V2 Vault:  ${BALANCER_V2_VAULT}`);
  console.log(`  Brain:              ${brainAddress}`);
  console.log(`  V3 Factories:       ${BASE_V3_FACTORIES.length} registered`);
  console.log("");
  console.log("  Next steps:");
  console.log("  1. Run configure script to register pools");
  console.log(`  2. Add to config.yaml: base_flash_bot_address: "${fbAddress}"`);
  console.log("  3. Set executor mode to 'onchain' in config.yaml");
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
