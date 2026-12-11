const { ethers, network } = require("hardhat");
const fs = require("fs");
const path = require("path");

const BALANCER_VAULT = "0xBA12222222228d8Ba445958a75a0704d566BF2C8";
const HP_ADDRESS = process.env.HONEYPOT_SCANNER_ADDRESS || "";

async function main() {
  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  Deploy SafeFlashArbitrage");
  console.log("=".repeat(60));
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} ETH`);

  console.log("\n[1/3] Deploying SafeFlashArbitrage...");
  const SF = await ethers.getContractFactory("SafeFlashArbitrage");
  const sf = await SF.deploy(BALANCER_VAULT);
  await sf.waitForDeployment();
  const sfAddr = await sf.getAddress();
  console.log(`  SafeFlashArbitrage: ${sfAddr}`);
  console.log(`  TX: ${sf.deploymentTransaction().hash}`);

  console.log("\n[2/3] Configuring...");
  let tx = await sf.setBalancerVault(BALANCER_VAULT);
  await tx.wait();
  console.log("  - Balancer Vault set");

  if (HP_ADDRESS) {
    tx = await sf.setHoneypotScanner(HP_ADDRESS);
    await tx.wait();
    console.log("  - HoneypotScanner linked");

    const hpAbi = ["function setTradingContract(address) external"];
    const hp = new ethers.Contract(HP_ADDRESS, hpAbi, deployer);
    tx = await hp.setTradingContract(sfAddr);
    await tx.wait();
    console.log("  - HoneypotScanner linked back");
  }

  console.log("\n[3/3] Saving...");
  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir);
  fs.writeFileSync(
    path.join(deployDir, `arbitrum_42161.json`),
    JSON.stringify({
      network: "arbitrum", chainId: 42161, deployer: deployer.address,
      timestamp: new Date().toISOString(),
      contracts: {
        HoneypotScanner: { address: HP_ADDRESS || null },
        SafeFlashArbitrage: { address: sfAddr, tx: sf.deploymentTransaction().hash },
      },
    }, null, 2)
  );

  // Save to bot .env
  const botEnv = path.join(__dirname, "..", "..", ".env");
  if (fs.existsSync(botEnv)) {
    let content = fs.readFileSync(botEnv, "utf-8");
    const key = "FLASH_ARB_CONTRACT_ARBITRUM";
    const re = new RegExp(`^${key}=.*$`, "m");
    if (re.test(content)) {
      content = content.replace(re, `${key}=${sfAddr}`);
    } else {
      content += `\n${key}=${sfAddr}\n`;
    }
    fs.writeFileSync(botEnv, content);
    console.log(`  Bot .env updated: ${key}=${sfAddr}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DONE!");
  console.log(`  HoneypotScanner:    ${HP_ADDRESS || "not linked"}`);
  console.log(`  SafeFlashArbitrage: ${sfAddr}`);
  console.log("=".repeat(60));
}

main().then(() => process.exit(0)).catch(e => { console.error(e); process.exit(1); });
