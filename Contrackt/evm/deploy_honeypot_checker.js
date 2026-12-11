/**
 * HoneypotChecker Deployment
 *
 * Deploys the stateless HoneypotChecker contract for batch token honeypot detection.
 * The contract has no constructor args, no storage, no owner — pure computation.
 * Called only via eth_call with stateOverride (free simulation).
 *
 * Usage:
 *   npx hardhat run deploy_honeypot_checker.js --network avalanche
 *   npx hardhat run deploy_honeypot_checker.js --network base
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY — deployer private key
 *   RPC_AVALANCHE        — Avalanche RPC URL (default: hardhat config)
 *   RPC_BASE             — Base RPC URL (default: hardhat config)
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

const SUPPORTED_NETWORKS = ["avalanche", "base"];

async function main() {
  if (!SUPPORTED_NETWORKS.includes(network.name)) {
    throw new Error(
      `Unsupported network: ${network.name}. Use: ${SUPPORTED_NETWORKS.join(", ")}`
    );
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  HoneypotChecker Deployment");
  console.log("=".repeat(60));
  console.log(`  Network:  ${network.name} (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} ${network.name === "base" ? "ETH" : "AVAX"}`);
  console.log("=".repeat(60));

  // Minimum 0.1 for deployment
  if (balance < ethers.parseEther("0.1")) {
    throw new Error("Insufficient balance for deployment (need >= 0.1)");
  }

  // Deploy HoneypotChecker (no constructor args)
  console.log("\n[1/2] Deploying HoneypotChecker...");
  const HoneypotChecker = await ethers.getContractFactory("HoneypotChecker");
  const checker = await HoneypotChecker.deploy();
  await checker.waitForDeployment();
  const checkerAddress = await checker.getAddress();
  console.log(`  HoneypotChecker deployed at: ${checkerAddress}`);
  console.log(`  TX: ${checker.deploymentTransaction().hash}`);

  // Save deployment info
  console.log("\n[2/2] Saving deployment info...");

  const deployInfo = {
    contract: "HoneypotChecker",
    network: network.name,
    chainId: Number(chainId),
    deployer: deployer.address,
    address: checkerAddress,
    tx: checker.deploymentTransaction().hash,
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir, { recursive: true });
  const deployFile = path.join(
    deployDir,
    `HoneypotChecker_${network.name}_${Number(chainId)}.json`
  );
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  HoneypotChecker: ${checkerAddress}`);
  console.log("");
  console.log("  Add to configs/config.yaml:");
  console.log("  security:");
  console.log("    honeypot_checker_addresses:");
  console.log(`      ${network.name}: "${checkerAddress}"`);
  console.log("    batch_scan_interval: 5m");
  console.log("    batch_size: 30");
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
