/**
 * LiquidationBot Deployment
 *
 * Deploys the LiquidationBot contract on BSC or Avalanche.
 * Configures protocol addresses (AAVE pool, comptrollers) and V3 factories.
 *
 * Usage:
 *   npx hardhat run deploy_liquidation.js --network bsc
 *   npx hardhat run deploy_liquidation.js --network avalanche
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY  — deployer private key
 *   BRAIN_ADDRESS         — (optional) brain wallet address
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

//  CHAIN-SPECIFIC CONFIGURATION

const CHAIN_CONFIG = {
  bsc: {
    wrappedNative: "0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c", // WBNB
    aavePool: "0x6807dc923806fE8Fd134338EABCA509979a7e0cB", // AAVE V3 Pool on BSC
    venusComptroller: "0xfD36E2c2a6789Db23113685031d7F16329158384",
    v3Factories: [
      { name: "PancakeSwap V3", factory: "0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865" },
    ],
    minBalance: "0.003", // BNB
    nativeSymbol: "BNB",
  },
  avalanche: {
    wrappedNative: "0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7", // WAVAX
    aavePool: "0x794a61358D6845594F94dc1DB02A252b5b4814aD", // AAVE V3 Pool on Avalanche
    benqiComptroller: "0x486Af39519B4Dc9a7fCcd318217352830E8AD9b4",
    v3Factories: [],
    minBalance: "0.1", // AVAX
    nativeSymbol: "AVAX",
  },
};

async function main() {
  const chainName = network.name;
  const chainCfg = CHAIN_CONFIG[chainName];
  if (!chainCfg) {
    throw new Error(
      `Unsupported network: ${chainName}. Supported: bsc, avalanche.\n` +
      `Usage: npx hardhat run deploy_liquidation.js --network bsc`
    );
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  LiquidationBot Deployment");
  console.log("=".repeat(60));
  console.log(`  Network:  ${chainName} (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} ${chainCfg.nativeSymbol}`);
  console.log("=".repeat(60));

  if (balance < ethers.parseEther(chainCfg.minBalance)) {
    throw new Error(
      `Insufficient balance (need >= ${chainCfg.minBalance} ${chainCfg.nativeSymbol})`
    );
  }

  // 1. Deploy LiquidationBot
  const brainAddress = process.env.BRAIN_ADDRESS || deployer.address;
  console.log(`\n[1/3] Deploying LiquidationBot...`);
  console.log(`  Brain:          ${brainAddress}`);
  console.log(`  WrappedNative:  ${chainCfg.wrappedNative}`);

  const LiquidationBot = await ethers.getContractFactory("LiquidationBot");
  const bot = await LiquidationBot.deploy(brainAddress, chainCfg.wrappedNative);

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
  console.log(`  LiquidationBot deployed at: ${botAddress}`);

  // 2. Configure protocol addresses
  console.log(`\n[2/3] Configuring protocol addresses...`);

  const contract = LiquidationBot.attach(botAddress);

  // Set AAVE V3 Pool
  if (chainCfg.aavePool) {
    try {
      let tx = await contract.setAavePool(chainCfg.aavePool);
      await tx.wait();
      console.log(`  - AAVE V3 Pool: ${chainCfg.aavePool} (OK)`);
    } catch (err) {
      console.log(`  - AAVE V3 Pool FAILED: ${err.message}`);
    }
  }

  // Set Venus Comptroller (BSC)
  if (chainCfg.venusComptroller) {
    try {
      let tx = await contract.setComptroller(0, chainCfg.venusComptroller); // 0 = Venus
      await tx.wait();
      console.log(`  - Venus Comptroller: ${chainCfg.venusComptroller} (OK)`);
    } catch (err) {
      console.log(`  - Venus Comptroller FAILED: ${err.message}`);
    }
  }

  // Set Benqi Comptroller (Avalanche)
  if (chainCfg.benqiComptroller) {
    try {
      let tx = await contract.setComptroller(2, chainCfg.benqiComptroller); // 2 = Benqi
      await tx.wait();
      console.log(`  - Benqi Comptroller: ${chainCfg.benqiComptroller} (OK)`);
    } catch (err) {
      console.log(`  - Benqi Comptroller FAILED: ${err.message}`);
    }
  }

  // Register V3 factories
  for (const factory of chainCfg.v3Factories) {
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
    contract: "LiquidationBot",
    network: chainName,
    chainId: Number(chainId),
    deployer: deployer.address,
    brain: brainAddress,
    address: botAddress,
    tx: deployTx.hash,
    wrappedNative: chainCfg.wrappedNative,
    aavePool: chainCfg.aavePool || null,
    venusComptroller: chainCfg.venusComptroller || null,
    benqiComptroller: chainCfg.benqiComptroller || null,
    v3Factories: chainCfg.v3Factories.map((f) => ({
      name: f.name,
      address: f.factory,
    })),
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir, { recursive: true });
  const deployFile = path.join(
    deployDir,
    `LiquidationBot_${chainName}_${chainId}.json`
  );
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  // Update .env
  const botEnvPath = path.join(__dirname, "..", "..", ".env");
  if (fs.existsSync(botEnvPath)) {
    let envContent = fs.readFileSync(botEnvPath, "utf-8");
    const envKey =
      chainName === "bsc"
        ? "BSC_LIQUIDATION_BOT_ADDRESS"
        : "AVALANCHE_LIQUIDATION_BOT_ADDRESS";
    const regex = new RegExp(`^${envKey}=.*$`, "m");
    if (regex.test(envContent)) {
      envContent = envContent.replace(regex, `${envKey}=${botAddress}`);
    } else {
      envContent += `\n# LiquidationBot (${chainName}) — deployed ${new Date().toISOString().split("T")[0]}\n${envKey}=${botAddress}\n`;
    }
    fs.writeFileSync(botEnvPath, envContent);
    console.log(`  Updated .env: ${envKey}=${botAddress}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  LiquidationBot: ${botAddress}`);
  console.log(`  Brain:          ${brainAddress}`);
  console.log(`  Network:        ${chainName}`);
  if (chainCfg.aavePool) {
    console.log(`  AAVE V3 Pool:   ${chainCfg.aavePool}`);
  }
  console.log("");
  console.log("  Next steps:");
  if (chainName === "bsc") {
    console.log(
      `  1. Add to config.yaml: liquidation.bsc_contract_address: "${botAddress}"`
    );
  } else {
    console.log(
      `  1. Add to config.yaml: liquidation.avalanche_contract_address: "${botAddress}"`
    );
  }
  console.log("  2. Set liquidation.enabled: true");
  console.log("  3. Restart neuroarb bot");
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
