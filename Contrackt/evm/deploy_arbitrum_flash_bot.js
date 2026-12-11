
const { ethers, network } = require("hardhat");
const fs = require("fs");
const path = require("path");

const BALANCER_V2_VAULT = "0xBA12222222228d8Ba445958a75a0704d566BF2C8";

async function main() {
  if (network.name !== "arbitrum") {
    throw new Error(`This script is for Arbitrum only. Got: ${network.name}`);
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  ArbitrumFlashBot Deployment");
  console.log("=".repeat(60));
  console.log(`  Network:  ${network.name} (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} ETH`);
  console.log("=".repeat(60));

  // Minimum 0.005 ETH for deployment
  if (balance < ethers.parseEther("0.005")) {
    throw new Error("Insufficient balance for deployment (need >= 0.005 ETH)");
  }

  // 1. Deploy ArbitrumFlashBot
  console.log("\n[1/3] Deploying ArbitrumFlashBot...");
  const brainAddress = process.env.BRAIN_ADDRESS || deployer.address;
  console.log(`  Brain address: ${brainAddress}`);

  const ArbitrumFlashBot = await ethers.getContractFactory("ArbitrumFlashBot");
  const flashBot = await ArbitrumFlashBot.deploy(BALANCER_V2_VAULT, brainAddress);
  await flashBot.waitForDeployment();
  const fbAddress = await flashBot.getAddress();
  console.log(`  ArbitrumFlashBot deployed at: ${fbAddress}`);
  console.log(`  TX: ${flashBot.deploymentTransaction().hash}`);

  // 2. Configure
  console.log("\n[2/3] Configuring...");

  // Set min profit: 0.0002 ETH (~$0.50 at $2500/ETH)
  tx = await flashBot.setMinProfitWei(ethers.parseEther("0.0002"));
  await tx.wait();
  console.log("  - MinProfitWei set to 0.0002 ETH");

  // Set max gas price: 10 gwei (Arbitrum L2 is cheap)
  tx = await flashBot.setMaxGasPrice(ethers.parseUnits("10", "gwei"));
  await tx.wait();
  console.log("  - MaxGasPrice set to 10 gwei");

  // 3. Save deployment
  console.log("\n[3/3] Saving deployment info...");

  const deployInfo = {
    contract: "ArbitrumFlashBot",
    network: network.name,
    chainId: Number(chainId),
    deployer: deployer.address,
    brain: brainAddress,
    address: fbAddress,
    tx: flashBot.deploymentTransaction().hash,
    balancerVault: BALANCER_V2_VAULT,
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir);
  const deployFile = path.join(deployDir, `ArbitrumFlashBot_${Number(chainId)}.json`);
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  // Update .env
  const botEnvPath = path.join(__dirname, "..", "..", ".env");
  if (fs.existsSync(botEnvPath)) {
    let envContent = fs.readFileSync(botEnvPath, "utf-8");
    const envKey = "ARBITRUM_FLASH_BOT_ADDRESS";
    const regex = new RegExp(`^${envKey}=.*$`, "m");
    if (regex.test(envContent)) {
      envContent = envContent.replace(regex, `${envKey}=${fbAddress}`);
    } else {
      envContent += `\n${envKey}=${fbAddress}\n`;
    }
    fs.writeFileSync(botEnvPath, envContent);
    console.log(`  Updated .env: ${envKey}=${fbAddress}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  ArbitrumFlashBot: ${fbAddress}`);
  console.log(`  Balancer V2 Vault: ${BALANCER_V2_VAULT}`);
  console.log(`  Brain: ${brainAddress}`);
  console.log("");
  console.log("  Next steps:");
  console.log("  1. Run configure_arbitrum_flash_bot.js to register pools");
  console.log(`  2. Add to config.yaml: arbitrum_flash_bot_address: "${fbAddress}"`);
  console.log("  3. Set executor mode to 'onchain' in config.yaml");
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
