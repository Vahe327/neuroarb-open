/**
 * SonicLiquidationBot Deployment
 *
 * Deploys the SonicLiquidationBot contract on Sonic (Chain ID 146).
 * Configures Aave V3 pool and SpookySwap V3 factory.
 *
 * Usage:
 *   npx hardhat run deploy_liquidation_sonic.js --network sonic
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY  — deployer private key
 *   BRAIN_ADDRESS         — (optional) brain wallet address
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

//  SONIC CHAIN CONFIGURATION

const SONIC_CONFIG = {
  wrappedNative: "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38", // wS (Wrapped Sonic)
  aavePool: "0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3", // Aave V3 Pool on Sonic
  pythOracle: "0x2880aB155794e7179c9eE2e38200202908C17B43", // Pyth oracle on Sonic
  v3Factories: [
    { name: "SpookySwap V3", factory: "0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad" },
    { name: "Shadow CL", factory: "0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7" },
  ],
  minBalance: "1.0", // S (Sonic native token)
  nativeSymbol: "S",
};

async function main() {
  const chainName = network.name;
  if (chainName !== "sonic") {
    throw new Error(
      `This script is for Sonic only. Got: ${chainName}\n` +
      `Usage: npx hardhat run deploy_liquidation_sonic.js --network sonic`
    );
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  SonicLiquidationBot Deployment");
  console.log("=".repeat(60));
  console.log(`  Network:  sonic (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} ${SONIC_CONFIG.nativeSymbol}`);
  console.log("=".repeat(60));

  if (balance < ethers.parseEther(SONIC_CONFIG.minBalance)) {
    throw new Error(
      `Insufficient balance (need >= ${SONIC_CONFIG.minBalance} ${SONIC_CONFIG.nativeSymbol})`
    );
  }

  // 1. Deploy SonicLiquidationBot
  const brainAddress = process.env.BRAIN_ADDRESS || deployer.address;
  console.log(`\n[1/3] Deploying SonicLiquidationBot...`);
  console.log(`  Brain:          ${brainAddress}`);
  console.log(`  WrappedNative:  ${SONIC_CONFIG.wrappedNative}`);

  const SonicLiquidationBot = await ethers.getContractFactory("SonicLiquidationBot");
  const bot = await SonicLiquidationBot.deploy(brainAddress, SONIC_CONFIG.wrappedNative);

  const deployTx = bot.deploymentTransaction();
  console.log(`  TX sent: ${deployTx.hash}`);
  console.log(`  Waiting for confirmation...`);

  let botAddress;
  try {
    await bot.waitForDeployment();
    botAddress = await bot.getAddress();
  } catch (err) {
    if (err.message && err.message.includes("indexing")) {
      const nonce = await ethers.provider.getTransactionCount(
        deployer.address,
        "latest"
      );
      botAddress = ethers.getCreateAddress({
        from: deployer.address,
        nonce: nonce - 1,
      });
      console.log(`  Warning: node indexing in progress, computed address from nonce`);
    } else {
      throw err;
    }
  }
  console.log(`  SonicLiquidationBot deployed at: ${botAddress}`);

  // 2. Configure protocol addresses
  console.log(`\n[2/3] Configuring protocol addresses...`);

  const contract = SonicLiquidationBot.attach(botAddress);

  // Set AAVE V3 Pool
  try {
    let tx = await contract.setAavePool(SONIC_CONFIG.aavePool);
    await tx.wait();
    console.log(`  - AAVE V3 Pool: ${SONIC_CONFIG.aavePool} (OK)`);
  } catch (err) {
    console.log(`  - AAVE V3 Pool FAILED: ${err.message}`);
  }

  // Set Pyth Oracle
  if (SONIC_CONFIG.pythOracle) {
    try {
      let tx = await contract.setPythOracle(SONIC_CONFIG.pythOracle);
      await tx.wait();
      console.log(`  - Pyth Oracle: ${SONIC_CONFIG.pythOracle} (OK)`);
    } catch (err) {
      console.log(`  - Pyth Oracle FAILED: ${err.message}`);
    }
  }

  // Register V3 factories (SpookySwap V3, Shadow CL)
  for (const factory of SONIC_CONFIG.v3Factories) {
    try {
      let tx = await contract.addV3Factory(factory.factory);
      await tx.wait();
      console.log(`  - ${factory.name}: ${factory.factory} (OK)`);
    } catch (err) {
      console.log(`  - ${factory.name}: FAILED (${err.message})`);
    }
  }

  // 3. Save deployment info
  console.log(`\n[3/3] Saving deployment info...`);

  const deployInfo = {
    contract: "SonicLiquidationBot",
    network: "sonic",
    chainId: Number(chainId),
    deployer: deployer.address,
    brain: brainAddress,
    address: botAddress,
    tx: deployTx.hash,
    wrappedNative: SONIC_CONFIG.wrappedNative,
    aavePool: SONIC_CONFIG.aavePool,
    v3Factories: SONIC_CONFIG.v3Factories.map((f) => ({
      name: f.name,
      address: f.factory,
    })),
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir, { recursive: true });
  const deployFile = path.join(
    deployDir,
    `SonicLiquidationBot_sonic_${chainId}.json`
  );
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  // Update .env
  const botEnvPath = path.join(__dirname, "..", "..", ".env");
  if (fs.existsSync(botEnvPath)) {
    let envContent = fs.readFileSync(botEnvPath, "utf-8");
    const envKey = "SONIC_LIQUIDATION_BOT_ADDRESS";
    const regex = new RegExp(`^${envKey}=.*$`, "m");
    if (regex.test(envContent)) {
      envContent = envContent.replace(regex, `${envKey}=${botAddress}`);
    } else {
      envContent += `\n# SonicLiquidationBot — deployed ${new Date().toISOString().split("T")[0]}\n${envKey}=${botAddress}\n`;
    }
    fs.writeFileSync(botEnvPath, envContent);
    console.log(`  Updated .env: ${envKey}=${botAddress}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  SonicLiquidationBot: ${botAddress}`);
  console.log(`  Brain:               ${brainAddress}`);
  console.log(`  Network:             sonic`);
  console.log(`  AAVE V3 Pool:        ${SONIC_CONFIG.aavePool}`);
  console.log("");
  console.log("  Next steps:");
  console.log(`  1. Add to config.yaml: liquidation.sonic_contract_address: "${botAddress}"`);
  console.log("  2. Set liquidation.sonic_enabled: true");
  console.log("  3. Restart neuroarb bot");
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
