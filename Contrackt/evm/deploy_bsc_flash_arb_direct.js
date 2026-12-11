/**
 * BSCFlashArbDirect Deployment
 *
 * Deploys the BSCFlashArbDirect contract on BNB Smart Chain.
 * Lightweight: NO pool registry, addresses passed directly in calldata.
 *
 * Usage:
 *   npx hardhat run deploy_bsc_flash_arb_direct.js --network bsc
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY  — deployer private key
 *   BRAIN_ADDRESS          — (optional) brain wallet address for execute()
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

// AAVE V3 Pool on BSC
const AAVE_V3_POOL = "0x6807dc923806fE8Fd134338EABCA509979a7e0cB";

// V3 factories to register for flash loan callback validation
const BSC_V3_FACTORIES = [
  {
    name: "PancakeSwap V3",
    factory: "0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865",
  },
  {
    name: "BiSwap V3",
    factory: "0x7C3d53606f9c03e7f54AbEb834828ECfA174B295",
  },
  {
    name: "Uniswap V3",
    factory: "0xdB1d10011AD0Ff90774D0C6Bb92e5C5c8b4461F7",
  },
  {
    name: "Thena Fusion",
    factory: "0x306F06C147f064A010530292A1EB6737c3e378e4",
  },
];

async function main() {
  if (network.name !== "bsc") {
    throw new Error(
      `This script is for BSC only. Got: ${network.name}. Use: npx hardhat run deploy_bsc_flash_arb_direct.js --network bsc`
    );
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  BSCFlashArbDirect Deployment (No Pool Registry)");
  console.log("=".repeat(60));
  console.log(`  Network:  ${network.name} (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} BNB`);
  console.log("=".repeat(60));

  if (balance < ethers.parseEther("0.003")) {
    throw new Error("Insufficient balance for deployment (need >= 0.003 BNB)");
  }

  // 1. Deploy BSCFlashArbDirect
  const brainAddress = process.env.BRAIN_ADDRESS || deployer.address;
  console.log(`\n[1/3] Deploying BSCFlashArbDirect...`);
  console.log(`  Brain: ${brainAddress}`);

  const BSCFlashArbDirect = await ethers.getContractFactory(
    "BSCFlashArbDirect"
  );
  const flashArb = await BSCFlashArbDirect.deploy(brainAddress);

  const deployTx = flashArb.deploymentTransaction();
  console.log(`  TX sent: ${deployTx.hash}`);
  console.log(`  Waiting for confirmation...`);

  let fbAddress;
  try {
    await flashArb.waitForDeployment();
    fbAddress = await flashArb.getAddress();
  } catch (err) {
    if (err.message && err.message.includes("indexing")) {
      const nonce = await ethers.provider.getTransactionCount(
        deployer.address,
        "latest"
      );
      fbAddress = ethers.getCreateAddress({
        from: deployer.address,
        nonce: nonce - 1,
      });
      console.log(
        `  Warning: node indexing in progress, computed address from nonce`
      );
    } else {
      throw err;
    }
  }
  console.log(`  BSCFlashArbDirect deployed at: ${fbAddress}`);

  // 2. Configure AAVE pool + V3 factories
  console.log(`\n[2/3] Configuring AAVE pool + V3 factories...`);

  const contract = BSCFlashArbDirect.attach(fbAddress);

  try {
    let tx = await contract.setAavePool(AAVE_V3_POOL);
    await tx.wait();
    console.log(`  - AAVE V3 Pool set: ${AAVE_V3_POOL}`);
  } catch (err) {
    console.log(`  - AAVE V3 Pool FAILED: ${err.message}`);
  }

  try {
    let tx = await contract.setMinProfitWei(ethers.parseEther("0.001"));
    await tx.wait();
    console.log(`  - MinProfitWei: 0.001 BNB`);
  } catch (err) {
    console.log(`  - MinProfitWei FAILED: ${err.message}`);
  }

  try {
    let tx = await contract.setMaxGasPrice(ethers.parseUnits("10", "gwei"));
    await tx.wait();
    console.log(`  - MaxGasPrice: 10 gwei`);
  } catch (err) {
    console.log(`  - MaxGasPrice FAILED: ${err.message}`);
  }

  for (const factory of BSC_V3_FACTORIES) {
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
    contract: "BSCFlashArbDirect",
    network: network.name,
    chainId: Number(chainId),
    deployer: deployer.address,
    brain: brainAddress,
    address: fbAddress,
    tx: deployTx.hash,
    aavePool: AAVE_V3_POOL,
    v3Factories: BSC_V3_FACTORIES.map((f) => ({
      name: f.name,
      address: f.factory,
    })),
    config: {
      minProfitWei: ethers.parseEther("0.001").toString(),
      maxGasPrice: ethers.parseUnits("10", "gwei").toString(),
    },
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir, { recursive: true });
  const deployFile = path.join(deployDir, `BSCFlashArbDirect_bsc_56.json`);
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  // Update .env
  const botEnvPath = path.join(__dirname, "..", "..", ".env");
  if (fs.existsSync(botEnvPath)) {
    let envContent = fs.readFileSync(botEnvPath, "utf-8");
    const envKey = "BSC_FLASH_BOT_ADDRESS";
    const regex = new RegExp(`^${envKey}=.*$`, "m");
    if (regex.test(envContent)) {
      envContent = envContent.replace(regex, `${envKey}=${fbAddress}`);
    } else {
      envContent += `\n# BSCFlashArbDirect — on-chain flash executor without pool registry (deployed ${new Date().toISOString().split("T")[0]})\n${envKey}=${fbAddress}\n`;
    }
    fs.writeFileSync(botEnvPath, envContent);
    console.log(`  Updated .env: ${envKey}=${fbAddress}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  BSCFlashArbDirect: ${fbAddress}`);
  console.log(`  Brain:             ${brainAddress}`);
  console.log(`  AAVE V3 Pool:      ${AAVE_V3_POOL}`);
  console.log(`  V3 Factories:      ${BSC_V3_FACTORIES.length} registered`);
  console.log("");
  console.log("  No pool registration needed! Addresses passed in calldata.");
  console.log("");
  console.log("  Next steps:");
  console.log(
    `  1. Add to config.yaml: bsc_flash_bot_address: "${fbAddress}"`
  );
  console.log("  2. Restart neuroarb bot");
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
