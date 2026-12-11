/**
 * NeuroArb SonicFlashBot Deployment
 *
 * Deploys SonicFlashBot on Sonic L1 (Chain ID 146, ~0.5s blocks, EIP-1559).
 * Extended contract with V2 flash swap + V3 flash support.
 *
 * Sonic DEX ecosystem:
 *   - SpookySwap V2 (fee 20 bps)     — type 0 (UniswapV2)
 *   - SushiSwap V2 (fee 30 bps)      — type 0 (UniswapV2)
 *   - SpookySwap V3 (variable fee)    — type 1 (UniswapV3)
 *   - Shadow AMM (Solidly volatile+stable) — type 2 (Solidly)
 *   - Equalizer (Solidly volatile+stable)  — type 2 (Solidly)
 *
 * Flash loan sources on Sonic:
 *   - BEETS Vault (Balancer V2 fork) @ 0xBA12222222228d8Ba445958a75a0704d566BF2C8  — 0% fee
 *   - Aave V3 Pool                   @ 0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3  — 5 bps fee
 *   - SpookySwap V3 pools            — 0% (flash swap, not explicit flash loan)
 *
 * Usage:
 *   npx hardhat run deploy_sonic_flash_bot.js --network sonic
 *
 * Env:
 *   DEPLOYER_PRIVATE_KEY  — deployer private key
 *   RPC_SONIC             — RPC URL (default: http://127.0.0.1:18545)
 *   BRAIN_ADDRESS         — (optional) brain wallet for setBrain()
 */

const hre = require("hardhat");
const { ethers, network } = hre;
const fs = require("fs");
const path = require("path");

// BEETS Vault = Balancer V2 fork on Sonic (0% flash loan fee)
const BEETS_VAULT = "0xBA12222222228d8Ba445958a75a0704d566BF2C8";

// Aave V3 Pool on Sonic (5 bps flash loan fee, backup source)
const AAVE_V3_POOL = "0x5362dBb1e601abF3a4c14c22ffEdA64042E5eAA3";

// V3/Algebra factories (for addV3Factory registration — callback verification)
const SONIC_V3_FACTORIES = [
  {
    name: "SpookySwap V3",
    factory: "0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad",
  },
  {
    name: "Shadow CL (Ramses)",
    factory: "0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7",
  },
  {
    name: "SwapX (Algebra V4)",
    factory: "0x8121a3F8c4176E9765deEa0B95FA2BDfD3016794",
  },
];

// Wrapped Sonic (wS) — native token wrapper
const WRAPPED_SONIC = "0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38";

async function main() {
  if (network.name !== "sonic") {
    throw new Error(`This script is for Sonic only. Got: ${network.name}`);
  }

  const [deployer] = await ethers.getSigners();
  const chainId = (await ethers.provider.getNetwork()).chainId;
  const balance = await ethers.provider.getBalance(deployer.address);

  console.log("=".repeat(60));
  console.log("  SonicFlashBot Deployment");
  console.log("=".repeat(60));
  console.log(`  Network:  ${network.name} (Chain ID: ${chainId})`);
  console.log(`  Deployer: ${deployer.address}`);
  console.log(`  Balance:  ${ethers.formatEther(balance)} S`);
  console.log("=".repeat(60));
  console.log("");
  console.log("  Flash Loan Sources:");
  console.log(`    BEETS Vault (0% fee): ${BEETS_VAULT}`);
  console.log(`    Aave V3 (5 bps fee):  ${AAVE_V3_POOL}`);
  console.log("");

  // Minimum 1 S for deployment (Sonic gas is cheap but deployment is ~3M gas)
  if (balance < ethers.parseEther("1.0")) {
    throw new Error("Insufficient balance for deployment (need >= 1.0 S)");
  }

  // 1. Deploy SonicFlashBot on Sonic
  console.log("[1/8] Deploying SonicFlashBot on Sonic...");
  const brainAddress = process.env.BRAIN_ADDRESS || deployer.address;
  console.log(`  Brain address: ${brainAddress}`);

  const SonicFlashBot = await ethers.getContractFactory("SonicFlashBot");
  const flashBot = await SonicFlashBot.deploy(BEETS_VAULT, brainAddress);
  await flashBot.waitForDeployment();
  const fbAddress = await flashBot.getAddress();
  console.log(`  SonicFlashBot deployed at: ${fbAddress}`);
  console.log(`  TX: ${flashBot.deploymentTransaction().hash}`);

  // 2. Set Aave V3 Pool for flash loan source 1
  console.log("\n[2/8] Setting Aave V3 Pool...");
  let tx = await flashBot.setAavePool(AAVE_V3_POOL);
  await tx.wait();
  console.log(`  - Aave V3 Pool set to: ${AAVE_V3_POOL}`);

  // 3. Configure min profit and gas price
  console.log("\n[3/8] Configuring min profit and gas price...");

  // Set min profit: 0 (Go backend handles minProfit calculation with gas costs)
  tx = await flashBot.setMinProfitWei(0);
  await tx.wait();
  console.log("  - MinProfitWei set to 0 (backend controls min profit)");

  // Set max gas price: 200 gwei (Sonic typical 10-50 gwei, spikes to 100+)
  tx = await flashBot.setMaxGasPrice(ethers.parseUnits("200", "gwei"));
  await tx.wait();
  console.log("  - MaxGasPrice set to 200 gwei");

  // 4. Register V3 factories for callback verification
  console.log("\n[4/8] Registering V3 factories...");

  for (const factory of SONIC_V3_FACTORIES) {
    try {
      // Validate address before calling
      if (!ethers.isAddress(factory.factory)) {
        console.log(`  - ${factory.name}: SKIPPED (invalid address)`);
        continue;
      }
      tx = await flashBot.addV3Factory(factory.factory);
      await tx.wait();
      console.log(`  - ${factory.name}: ${factory.factory} (registered)`);
    } catch (err) {
      console.log(
        `  - ${factory.name}: ${factory.factory} (FAILED: ${err.message})`
      );
    }
  }

  // 5. Register SushiSwap V3 factory
  console.log("\n[5/8] Registering SushiSwap V3 factory...");
  try {
    const SUSHI_V3_FACTORY = "0x46B3fDF7b5CDe91Ac049936bF0bDb12c5d22202e";
    tx = await flashBot.addV3Factory(SUSHI_V3_FACTORY);
    await tx.wait();
    console.log(`  - SushiSwap V3: ${SUSHI_V3_FACTORY} (registered)`);
  } catch (err) {
    console.log(`  - SushiSwap V3 registration FAILED: ${err.message}`);
  }

  // 6. Register FeeM (90% gas refund program on Sonic)
  console.log("\n[6/8] Registering FeeM...");
  try {
    tx = await flashBot.registerMe();
    await tx.wait();
    console.log("  - FeeM registration successful (selfRegister(249))");
  } catch (err) {
    console.log(`  - FeeM registration FAILED: ${err.message}`);
    console.log("    (Can retry later via contract.registerMe())");
  }

  // 7. Verify deployment
  console.log("\n[7/8] Verifying deployment...");
  const onChainBrain = await flashBot.brain();
  const onChainVault = await flashBot.balancerVault();
  const onChainAave = await flashBot.aavePool();
  const onChainOwner = await flashBot.owner();
  console.log(`  Owner:          ${onChainOwner}`);
  console.log(`  Brain:          ${onChainBrain}`);
  console.log(`  Balancer Vault: ${onChainVault}`);
  console.log(`  Aave Pool:      ${onChainAave}`);

  // Verify BEETS vault has flash loan liquidity
  try {
    const beetsVault = new ethers.Contract(
      BEETS_VAULT,
      [
        "function getProtocolFeesCollector() external view returns (address)",
      ],
      deployer
    );
    const collector = await beetsVault.getProtocolFeesCollector();
    console.log(`  BEETS Fee Collector: ${collector}`);

    // Check fee percentage
    const feeCollector = new ethers.Contract(
      collector,
      [
        "function getFlashLoanFeePercentage() external view returns (uint256)",
      ],
      deployer
    );
    const feePct = await feeCollector.getFlashLoanFeePercentage();
    console.log(
      `  BEETS Flash Loan Fee: ${ethers.formatUnits(feePct, 18)}% (${feePct === 0n ? "FREE!" : "has fee"})`
    );
  } catch (err) {
    console.log(`  BEETS Vault check failed: ${err.message}`);
  }

  // Check wS balance on BEETS vault (flash loan liquidity)
  try {
    const wsToken = new ethers.Contract(
      WRAPPED_SONIC,
      ["function balanceOf(address) external view returns (uint256)"],
      deployer
    );
    const vaultWS = await wsToken.balanceOf(BEETS_VAULT);
    console.log(
      `  BEETS Vault wS balance: ${ethers.formatEther(vaultWS)} wS`
    );
  } catch (err) {
    console.log(`  wS balance check failed: ${err.message}`);
  }

  // 8. Save deployment info
  console.log("\n[8/8] Saving deployment info...");

  const deployInfo = {
    contract: "SonicFlashBot",
    deployedAs: "SonicFlashBot",
    network: network.name,
    chainId: Number(chainId),
    deployer: deployer.address,
    brain: brainAddress,
    address: fbAddress,
    tx: flashBot.deploymentTransaction().hash,
    flashLoanSources: {
      primary: {
        name: "BEETS Vault (Balancer V2 fork)",
        address: BEETS_VAULT,
        fee: "0%",
        flashSource: 0,
      },
      secondary: {
        name: "Aave V3 Pool",
        address: AAVE_V3_POOL,
        fee: "0.05%",
        flashSource: 1,
      },
    },
    dexes: {
      spookyswap_v2: {
        factory: "0xEE4bC42157cf65291Ba2FE839AE127e3Cc76f741",
        type: 0,
        fee: 20,
      },
      sushiswap: {
        factory: "0xc35DADB65012eC5796536bD9864eD8773aBc74C4",
        type: 0,
        fee: 30,
      },
      shadow: {
        factory: "0x2dA25E7446A70D7be65e4fDA74E1C1B74433951d",
        type: 2,
        fee: "variable",
      },
      equalizer: {
        factory: "0xDDD9845Ba0D8f38d3045f804f67A1a8B9A528FcC",
        type: 2,
        fee: "variable",
      },
      spookyswap_v3: {
        factory: "0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad",
        type: 1,
        fee: "variable",
      },
    },
    wrappedNative: WRAPPED_SONIC,
    config: {
      minProfitWei: "0",
      maxGasPrice: ethers.parseUnits("200", "gwei").toString(),
    },
    timestamp: new Date().toISOString(),
  };

  const deployDir = path.join(__dirname, "deployments");
  if (!fs.existsSync(deployDir)) fs.mkdirSync(deployDir);
  const deployFile = path.join(
    deployDir,
    `SonicFlashBot_sonic_${Number(chainId)}.json`
  );
  fs.writeFileSync(deployFile, JSON.stringify(deployInfo, null, 2));
  console.log(`  Saved to: ${deployFile}`);

  // Update .env
  const botEnvPath = path.join(__dirname, "..", "..", ".env");
  if (fs.existsSync(botEnvPath)) {
    let envContent = fs.readFileSync(botEnvPath, "utf-8");
    const envKey = "SONIC_FLASH_BOT_ADDRESS";
    const regex = new RegExp(`^${envKey}=.*$`, "m");
    if (regex.test(envContent)) {
      envContent = envContent.replace(regex, `${envKey}=${fbAddress}`);
    } else {
      envContent += `\n# SonicFlashBot — on-chain executor (deployed ${new Date().toISOString().split("T")[0]})\n${envKey}=${fbAddress}\n`;
    }
    fs.writeFileSync(botEnvPath, envContent);
    console.log(`  Updated .env: ${envKey}=${fbAddress}`);
  }

  console.log("\n" + "=".repeat(60));
  console.log("  DEPLOYMENT COMPLETE");
  console.log("=".repeat(60));
  console.log(`  SonicFlashBot:     ${fbAddress}`);
  console.log(`  BEETS Vault (0%):  ${BEETS_VAULT}`);
  console.log(`  Aave V3 (5 bps):   ${AAVE_V3_POOL}`);
  console.log(`  Brain:             ${brainAddress}`);
  console.log("");
  console.log("  Flash Loan Priority:");
  console.log("    1. BEETS Vault (flashSource=0) — 0% fee, preferred");
  console.log("    2. Aave V3 (flashSource=1)     — 5 bps fee, backup");
  console.log("");
  console.log("  Next steps:");
  console.log(
    `  1. Add to config.yaml: sonic_flash_bot_address: "${fbAddress}"`
  );
  console.log(
    `  2. Or set env: export SONIC_FLASH_BOT_ADDRESS=${fbAddress}`
  );
  console.log("  3. Restart neuroarb bot");
  console.log(
    "  4. Bot will auto-discover pools and start block-by-block scanning"
  );
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
