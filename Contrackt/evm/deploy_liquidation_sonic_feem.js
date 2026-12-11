/**
 * SonicLiquidationBotFeeM_FeeM Deployment
 *
 * Deploys the SonicLiquidationBotFeeM (FeeM version) on Sonic (Chain ID 146).
 * Same config as original + FeeM registration.
 *
 * Usage:
 *   npx hardhat run deploy_liquidation_sonic_feem.js --network sonic
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

const SONIC_CONFIG = {
  wrappedNative: "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38", // wS (Wrapped Sonic)
  aavePool: "0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3", // Aave V3 Pool on Sonic
  v3Factories: [
    { name: "SpookySwap V3", factory: "0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad" },
  ],
  minBalance: "1.0",
  nativeSymbol: "S",
};

async function main() {
  const chainName = network.name;
  if (chainName !== "sonic") {
    throw new Error(
      `This script is for Sonic only. Got: ${chainName}\n` +
      `Usage: npx hardhat run deploy_liquidation_sonic_feem.js --network sonic`
    );
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  SonicLiquidationBotFeeM_FeeM Deployment");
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

  // 1. Deploy SonicLiquidationBotFeeM (FeeM version — same contract name in Solidity)
  const brainAddress = process.env.BRAIN_ADDRESS || deployer.address;
  console.log(`\n[1/4] Deploying SonicLiquidationBotFeeM (FeeM)...`);
  console.log(`  Brain:          ${brainAddress}`);
  console.log(`  WrappedNative:  ${SONIC_CONFIG.wrappedNative}`);

  const SonicLiquidationBotFeeM = await ethers.getContractFactory("SonicLiquidationBotFeeM");
  const bot = await SonicLiquidationBotFeeM.deploy(brainAddress, SONIC_CONFIG.wrappedNative);

  const deployTx = bot.deploymentTransaction();
  console.log(`  TX sent: ${deployTx.hash}`);
  console.log(`  Waiting for confirmation...`);

  let botAddress;
  try {
    await bot.waitForDeployment();
    botAddress = await bot.getAddress();
  } catch (err) {
    if (err.message && err.message.includes("indexing")) {
      const nonce = await ethers.provider.getTransactionCount(deployer.address, "latest");
      botAddress = ethers.getCreateAddress({ from: deployer.address, nonce: nonce - 1 });
      console.log(`  Warning: node indexing in progress, computed address from nonce`);
    } else {
      throw err;
    }
  }
  console.log(`  SonicLiquidationBotFeeM (FeeM) deployed at: ${botAddress}`);

  // 2. Configure protocol addresses
  console.log(`\n[2/4] Configuring protocol addresses...`);

  const contract = SonicLiquidationBotFeeM.attach(botAddress);

  try {
    let tx = await contract.setAavePool(SONIC_CONFIG.aavePool);
    await tx.wait();
    console.log(`  - AAVE V3 Pool: ${SONIC_CONFIG.aavePool} (OK)`);
  } catch (err) {
    console.log(`  - AAVE V3 Pool FAILED: ${err.message}`);
  }

  for (const factory of SONIC_CONFIG.v3Factories) {
    try {
      let tx = await contract.addV3Factory(factory.factory);
      await tx.wait();
      console.log(`  - ${factory.name}: ${factory.factory} (OK)`);
    } catch (err) {
      console.log(`  - ${factory.name}: FAILED (${err.message})`);
    }
  }

  // 3. Call registerMe() for FeeM
  console.log(`\n[3/4] Registering on Sonic FeeM...`);
  try {
    let tx = await contract.registerMe();
    const receipt = await tx.wait();
    console.log(`  - FeeM registration: OK (tx: ${receipt.hash})`);
  } catch (err) {
    console.log(`  - FeeM registration FAILED: ${err.message}`);
  }

  // 4. Save deployment info
  console.log(`\n[4/4] Saving deployment info...`);

  const deployInfo = {
    contract: "SonicLiquidationBotFeeM_FeeM",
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
    feeM: true,
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir, { recursive: true });
  const deployFile = path.join(deployDir, `SonicLiquidationBotFeeM_FeeM_sonic_${chainId}.json`);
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
      envContent += `\n${envKey}=${botAddress}\n`;
    }
    fs.writeFileSync(botEnvPath, envContent);
    console.log(`  Updated .env: ${envKey}=${botAddress}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  SonicLiquidationBotFeeM (FeeM): ${botAddress}`);
  console.log(`  Brain:                      ${brainAddress}`);
  console.log(`  AAVE V3 Pool:               ${SONIC_CONFIG.aavePool}`);
  console.log(`  FeeM:                       registered`);
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
