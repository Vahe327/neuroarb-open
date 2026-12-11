/**
 * BSCHoneypotChecker Deployment
 *
 * Deploys the stateless BSCHoneypotChecker contract for batch token honeypot detection on BSC.
 * Enhanced version with support for V2, V3, Solidly (Thena), and DODO pool types,
 * plus proxy/mint/burn/access-control detection.
 *
 * The contract has no constructor args, no storage, no owner -- pure computation.
 * Called only via eth_call with stateOverride (free simulation).
 *
 * Usage:
 *   npx hardhat run deploy_bsc_honeypot_checker.js --network bsc
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY -- deployer private key
 *   RPC_BSC              -- BSC RPC URL (default: hardhat config)
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

async function main() {
  if (network.name !== "bsc") {
    throw new Error(
      `This script is for BSC only. Got: ${network.name}. Use: npx hardhat run deploy_bsc_honeypot_checker.js --network bsc`
    );
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  BSCHoneypotChecker Deployment");
  console.log("=".repeat(60));
  console.log(`  Network:  ${network.name} (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} BNB`);
  console.log("=".repeat(60));

  // BSC deployment is cheap (~0.01 BNB), but check for minimum
  if (balance < ethers.parseEther("0.02")) {
    throw new Error("Insufficient balance for deployment (need >= 0.02 BNB)");
  }

  // Deploy BSCHoneypotChecker (no constructor args)
  console.log("\n[1/2] Deploying BSCHoneypotChecker...");
  const BSCHoneypotChecker = await ethers.getContractFactory(
    "BSCHoneypotChecker"
  );
  const checker = await BSCHoneypotChecker.deploy();
  await checker.waitForDeployment();
  const checkerAddress = await checker.getAddress();
  console.log(`  BSCHoneypotChecker deployed at: ${checkerAddress}`);
  console.log(`  TX: ${checker.deploymentTransaction().hash}`);

  // Save deployment info
  console.log("\n[2/2] Saving deployment info...");

  const deployInfo = {
    contract: "BSCHoneypotChecker",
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
    `BSCHoneypotChecker_bsc_56.json`
  );
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  BSCHoneypotChecker: ${checkerAddress}`);
  console.log("");
  console.log("  Add to configs/config.yaml:");
  console.log("  security:");
  console.log("    honeypot_checker_addresses:");
  console.log(`      bsc: "${checkerAddress}"`);
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
