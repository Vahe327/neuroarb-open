/**
 * NeuroArb AvalancheFlashBot Deployment
 *
 * Deploys ArbitrumFlashBot on Avalanche C-Chain (same contract, different config).
 * Avalanche L1: ~2s blocks, EIP-1559, gas 25-50 gwei, native token AVAX.
 *
 * Usage:
 *   npx hardhat run deploy_avalanche_flash_bot.js --network avalanche
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY  — deployer private key
 *   RPC_AVALANCHE         — RPC URL
 *   BRAIN_ADDRESS         — (optional) brain wallet for setBrain()
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

const BALANCER_V2_VAULT = "0xBA12222222228d8Ba445958a75a0704d566BF2C8";

// Avalanche V3 factory addresses for addV3Factory registration
const AVALANCHE_V3_FACTORIES = [
  {
    name: "TraderJoe V2.1 LB Factory",
    factory: "0x8e42f2F4101563bF679975178e880FD87d3eFd4e",
  },
  {
    name: "SushiSwap V3",
    factory: "0x3e603C14aF37EBdaD31709C4f848Fc6aD5BEc715",
  },
  {
    name: "Pangolin V3 (Uniswap V3 fork)",
    factory: "0x1F98431c8aD98523631AE4a59f267346ea31F984",
  },
];

async function main() {
  if (network.name !== "avalanche") {
    throw new Error(`This script is for Avalanche only. Got: ${network.name}`);
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  AvalancheFlashBot Deployment (ArbitrumFlashBot on Avalanche)");
  console.log("=".repeat(60));
  console.log(`  Network:  ${network.name} (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} AVAX`);
  console.log("=".repeat(60));

  // Minimum 0.5 AVAX for deployment (gas is higher on L1)
  if (balance < ethers.parseEther("0.5")) {
    throw new Error("Insufficient balance for deployment (need >= 0.5 AVAX)");
  }

  // 1. Deploy ArbitrumFlashBot on Avalanche
  console.log("\n[1/5] Deploying ArbitrumFlashBot on Avalanche...");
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

  // Set min profit: 0.01 AVAX (~$0.50 at $50/AVAX)
  let tx = await flashBot.setMinProfitWei(ethers.parseEther("0.01"));
  await tx.wait();
  console.log("  - MinProfitWei set to 0.01 AVAX");

  // Set max gas price: 100 gwei (Avalanche L1 typical 25-50 gwei)
  tx = await flashBot.setMaxGasPrice(ethers.parseUnits("100", "gwei"));
  await tx.wait();
  console.log("  - MaxGasPrice set to 100 gwei");

  // 3. Register V3 factories
  console.log("\n[3/5] Registering V3 factories...");

  for (const factory of AVALANCHE_V3_FACTORIES) {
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
    deployedAs: "AvalancheFlashBot",
    network: network.name,
    chainId: Number(chainId),
    deployer: deployer.address,
    brain: brainAddress,
    address: fbAddress,
    tx: flashBot.deploymentTransaction().hash,
    balancerVault: BALANCER_V2_VAULT,
    v3Factories: AVALANCHE_V3_FACTORIES.map((f) => ({
      name: f.name,
      address: f.factory,
    })),
    config: {
      minProfitWei: ethers.parseEther("0.01").toString(),
      maxGasPrice: ethers.parseUnits("100", "gwei").toString(),
    },
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir);
  const deployFile = path.join(deployDir, `AvalancheFlashBot_${Number(chainId)}.json`);
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  // Update .env
  const botEnvPath = path.join(__dirname, "..", "..", ".env");
  if (fs.existsSync(botEnvPath)) {
    let envContent = fs.readFileSync(botEnvPath, "utf-8");
    const envKey = "AVALANCHE_FLASH_BOT_ADDRESS";
    const regex = new RegExp(`^${envKey}=.*$`, "m");
    if (regex.test(envContent)) {
      envContent = envContent.replace(regex, `${envKey}=${fbAddress}`);
    } else {
      envContent += `\n# AvalancheFlashBot — on-chain executor (deployed ${new Date().toISOString().split('T')[0]})\nAVALANCHE_FLASH_BOT_ADDRESS=${fbAddress}\n`;
    }
    fs.writeFileSync(botEnvPath, envContent);
    console.log(`  Updated .env: ${envKey}=${fbAddress}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  AvalancheFlashBot:  ${fbAddress}`);
  console.log(`  Balancer V2 Vault:  ${BALANCER_V2_VAULT}`);
  console.log(`  Brain:              ${brainAddress}`);
  console.log(`  V3 Factories:       ${AVALANCHE_V3_FACTORIES.length} registered`);
  console.log("");
  console.log("  Next steps:");
  console.log("  1. Run configure script to register pools");
  console.log(`  2. Add to config.yaml: avalanche_flash_bot_address: "${fbAddress}"`);
  console.log("  3. Restart neuroarb bot");
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
