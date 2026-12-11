require("dotenv").config();
require("@nomicfoundation/hardhat-ethers");

const DEPLOYER_KEY = process.env.DEPLOYER_PRIVATE_KEY || "0x" + "0".repeat(64);

module.exports = {
  solidity: {
    version: "0.8.24",
    settings: {
      optimizer: { enabled: true, runs: 1 },
      viaIR: true,
    },
  },
  networks: {
    arbitrum: {
      url: process.env.RPC_ARBITRUM || "https://arb1.arbitrum.io/rpc",
      chainId: 42161,
      accounts: [DEPLOYER_KEY],
    },
    bsc: {
      url: process.env.RPC_BSC || "https://bsc-dataseed1.binance.org/",
      chainId: 56,
      accounts: [DEPLOYER_KEY],
      gasPrice: 1000000000, // 1 gwei (BSC typical 0.05-1 gwei)
    },
    base: {
      url: process.env.RPC_BASE || "https://mainnet.base.org",
      chainId: 8453,
      accounts: [DEPLOYER_KEY],
    },
    avalanche: {
      url: process.env.RPC_AVALANCHE || "https://api.avax.network/ext/bc/C/rpc",
      chainId: 43114,
      accounts: [DEPLOYER_KEY],
    },
    sonic: {
      url: process.env.RPC_SONIC || "http://127.0.0.1:18545",
      chainId: 146,
      accounts: [DEPLOYER_KEY],
    },
  },
  paths: {
    sources: "./contracts",
    cache: "./cache",
    artifacts: "./artifacts",
  },
};
