/**
 * Configure BaseFlashBot after deployment
 * Registers remaining V3 factories
 *
 * Usage: npx hardhat run configure_base_flash_bot.js --network base
 */

const hre = require("hardhat");
const { ethers } = hre;

const CONTRACT_ADDRESS = process.env.FLASH_BOT_ADDRESS;

const V3_FACTORIES = [
  { name: "PancakeSwapV3", factory: "0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865" },
  { name: "Aerodrome Slipstream", factory: "0xeC8E5342B19977B4eF8892e02D8DAEcfa1315831" },
  { name: "SushiSwapV3", factory: "0xc35DADB65012eC5796536bD9864eD8773aBc74C4" },
];

async function main() {
  const [deployer] = await ethers.getSigners();
  console.log("Deployer:", deployer.address);

  const balance = await ethers.provider.getBalance(deployer.address);
  console.log("Balance:", ethers.formatEther(balance), "ETH\n");

  const flashBot = await ethers.getContractAt("ArbitrumFlashBot", CONTRACT_ADDRESS);

  // Check current state
  const owner = await flashBot.owner();
  const brain = await flashBot.brain();
  const minProfit = await flashBot.minProfitWei();
  const maxGas = await flashBot.maxGasPrice();
  console.log("Owner:", owner);
  console.log("Brain:", brain);
  console.log("MinProfit:", ethers.formatEther(minProfit), "ETH");
  console.log("MaxGasPrice:", ethers.formatUnits(maxGas, "gwei"), "gwei");

  // Register V3 factories
  console.log("\nRegistering V3 factories...");
  for (const f of V3_FACTORIES) {
    try {
      // Check if already registered
      const isApproved = await flashBot.approvedV3Factories(f.factory);
      if (isApproved) {
        console.log(`  = ${f.name}: ${f.factory} (already registered)`);
        continue;
      }
      const tx = await flashBot.addV3Factory(f.factory);
      const receipt = await tx.wait();
      console.log(`  + ${f.name}: ${f.factory} (OK, gas: ${receipt.gasUsed})`);
    } catch (err) {
      console.log(`  ! ${f.name}: ${f.factory} (FAILED: ${err.reason || err.message.slice(0, 120)})`);
    }
  }

  const finalBalance = await ethers.provider.getBalance(deployer.address);
  console.log("\nRemaining balance:", ethers.formatEther(finalBalance), "ETH");
  console.log("Done!");
}

main().then(() => process.exit(0)).catch(e => { console.error(e); process.exit(1); });
