const { ethers } = require("hardhat");

async function main() {
  const [signer] = await ethers.getSigners();
  const balance = await ethers.provider.getBalance(signer.address);
  console.log("Address:", signer.address);
  console.log("Balance:", ethers.formatEther(balance), "ETH");
}

main().then(() => process.exit(0)).catch(e => { console.error(e); process.exit(1); });
