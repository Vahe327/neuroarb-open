
const { ethers, network } = require("hardhat");

// Key tokens on Arbitrum
const WETH   = "0x82aF49447D8a07e3bd95BD0d56f35241523fBab1";
const USDC   = "0xaf88d065e77c8cC2239327C5EDb3A432268e5831";
const USDCe  = "0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8";
const USDT   = "0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9";
const WBTC   = "0x2f2a2543B76A4166549F7AaB2e75Bef0aefC5B0f";
const ARB    = "0x912CE59144191C1204E64559FE8253a0e49E6548";
const GMX    = "0xfc5A1A6EB076a2C7aD06eD22C90d7E710E35ad0a";

const BASE_TOKENS = [WETH, USDC, USDCe, USDT, WBTC, ARB, GMX];

// V2 Factories
const V2_FACTORIES = [
  { name: "UniswapV2",   address: "0xf1D7CC64Fb4452F05c498126312eBE29f30Fbcf9", fee: 30 },
  { name: "SushiSwap",   address: "0xc35DADB65012eC5796536bD9864eD8773aBc74C4", fee: 30 },
  { name: "CamelotV2",   address: "0x6EcCab422D763aC031210895C81787E87B43A652", fee: 30 },
  { name: "TraderJoeV2",  address: "0x8e42f2F4101563bF679975178e880FD87d3eFd4e", fee: 30 },
  { name: "Zyberswap",   address: "0xAC2ee06A14c52570Ef3B9812Ed240BCe359772e7", fee: 30 },
];

// V3 Factories
const V3_FACTORIES = [
  { name: "UniswapV3",    address: "0x1F98431c8aD98523631AE4a59f267346ea31F984", fees: [100, 500, 3000, 10000] },
  { name: "PancakeV3",    address: "0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865", fees: [100, 500, 2500, 10000] },
  { name: "SushiSwapV3",  address: "0x1af415a1EbA07a4986a52B6f2e7dE7003D82231e", fees: [100, 500, 3000, 10000] },
];

// Pool Type IDs (matching Solidity PoolType enum)
const POOL_TYPE_V2      = 0;
const POOL_TYPE_V3      = 1;
const POOL_TYPE_SOLIDLY = 2;
const POOL_TYPE_ALGEBRA = 3;
const POOL_TYPE_LB      = 4;

// ABI Fragments
const V2_FACTORY_ABI = [
  "function getPair(address,address) view returns (address)",
  "function allPairsLength() view returns (uint256)",
];

const V3_FACTORY_ABI = [
  "function getPool(address,address,uint24) view returns (address)",
];

const PAIR_ABI = [
  "function token0() view returns (address)",
  "function token1() view returns (address)",
];

const ERC20_ABI = [
  "function decimals() view returns (uint8)",
  "function symbol() view returns (string)",
];

const FLASH_BOT_ABI = [
  "function registerPoolBatch((address pool, uint8 poolType, address token0, address token1, uint8 decimals0, uint8 decimals1, uint24 fee, bool active)[])",
  "function getPoolCount() view returns (uint256)",
  "function owner() view returns (address)",
  "function setAuthorized(address,bool)",
];

// Decimals cache
const knownDecimals = {
  [WETH.toLowerCase()]: 18,
  [USDC.toLowerCase()]: 6,
  [USDCe.toLowerCase()]: 6,
  [USDT.toLowerCase()]: 6,
  [WBTC.toLowerCase()]: 8,
  [ARB.toLowerCase()]: 18,
  [GMX.toLowerCase()]: 18,
};

async function getDecimals(provider, token) {
  const key = token.toLowerCase();
  if (knownDecimals[key] !== undefined) return knownDecimals[key];
  try {
    const erc20 = new ethers.Contract(token, ERC20_ABI, provider);
    const dec = await erc20.decimals();
    knownDecimals[key] = Number(dec);
    return Number(dec);
  } catch {
    return 18; // default
  }
}

async function discoverV2Pools(provider, factory) {
  const pools = [];
  const v2Factory = new ethers.Contract(factory.address, V2_FACTORY_ABI, provider);

  for (let i = 0; i < BASE_TOKENS.length; i++) {
    for (let j = i + 1; j < BASE_TOKENS.length; j++) {
      const tokenA = BASE_TOKENS[i];
      const tokenB = BASE_TOKENS[j];

      try {
        const pair = await v2Factory.getPair(tokenA, tokenB);
        if (pair === ethers.ZeroAddress) continue;

        // Get canonical token order
        const pairContract = new ethers.Contract(pair, PAIR_ABI, provider);
        const token0 = await pairContract.token0();
        const token1 = await pairContract.token1();
        const dec0 = await getDecimals(provider, token0);
        const dec1 = await getDecimals(provider, token1);

        pools.push({
          pool: pair,
          poolType: POOL_TYPE_V2,
          token0,
          token1,
          decimals0: dec0,
          decimals1: dec1,
          fee: factory.fee,
          active: true,
        });
      } catch (e) {
        // Pool doesn't exist for this pair
      }
    }
  }

  return pools;
}

async function discoverV3Pools(provider, factory) {
  const pools = [];
  const v3Factory = new ethers.Contract(factory.address, V3_FACTORY_ABI, provider);

  for (let i = 0; i < BASE_TOKENS.length; i++) {
    for (let j = i + 1; j < BASE_TOKENS.length; j++) {
      for (const fee of factory.fees) {
        try {
          const pool = await v3Factory.getPool(BASE_TOKENS[i], BASE_TOKENS[j], fee);
          if (pool === ethers.ZeroAddress) continue;

          // Canonical order: token with lower address is token0
          let token0, token1;
          if (BigInt(BASE_TOKENS[i]) < BigInt(BASE_TOKENS[j])) {
            token0 = BASE_TOKENS[i];
            token1 = BASE_TOKENS[j];
          } else {
            token0 = BASE_TOKENS[j];
            token1 = BASE_TOKENS[i];
          }

          const dec0 = await getDecimals(provider, token0);
          const dec1 = await getDecimals(provider, token1);

          pools.push({
            pool,
            poolType: POOL_TYPE_V3,
            token0,
            token1,
            decimals0: dec0,
            decimals1: dec1,
            fee,
            active: true,
          });
        } catch {
          // Pool doesn't exist
        }
      }
    }
  }

  return pools;
}

async function main() {
  if (network.name !== "arbitrum") {
    throw new Error(`Arbitrum only. Got: ${network.name}`);
  }

  const contractAddr = process.env.ARBITRUM_FLASH_BOT_ADDRESS;
  if (!contractAddr) {
    throw new Error("Set ARBITRUM_FLASH_BOT_ADDRESS env variable");
  }

  const [deployer] = await ethers.getSigners();
  const provider = ethers.provider;

  console.log("=".repeat(60));
  console.log("  ArbitrumFlashBot Configuration");
  console.log("=".repeat(60));
  console.log(`  Contract:  ${contractAddr}`);
  console.log(`  Deployer:  ${deployer.address}`);
  console.log("=".repeat(60));

  const flashBot = new ethers.Contract(contractAddr, FLASH_BOT_ABI, deployer);

  // Check ownership
  const owner = await flashBot.owner();
  if (owner.toLowerCase() !== deployer.address.toLowerCase()) {
    throw new Error(`Not owner. Owner: ${owner}, Deployer: ${deployer.address}`);
  }

  const existingPools = await flashBot.getPoolCount();
  console.log(`\n  Existing pools in contract: ${existingPools}`);

  // Discover V2 pools
  console.log("\n[1/3] Discovering V2 pools...");
  let allPools = [];

  for (const factory of V2_FACTORIES) {
    const pools = await discoverV2Pools(provider, factory);
    console.log(`  ${factory.name}: ${pools.length} pools`);
    allPools.push(...pools);
  }

  // Discover V3 pools
  console.log("\n[2/3] Discovering V3 pools...");

  for (const factory of V3_FACTORIES) {
    const pools = await discoverV3Pools(provider, factory);
    console.log(`  ${factory.name}: ${pools.length} pools`);
    allPools.push(...pools);
  }

  console.log(`\n  Total discovered: ${allPools.length} pools`);

  if (allPools.length === 0) {
    console.log("  No pools to register. Done.");
    return;
  }

  // Deduplicate by pool address
  const seen = new Set();
  const uniquePools = [];
  for (const p of allPools) {
    const key = p.pool.toLowerCase();
    if (!seen.has(key)) {
      seen.add(key);
      uniquePools.push(p);
    }
  }
  console.log(`  Unique pools: ${uniquePools.length}`);

  // Register in batches of 100
  console.log("\n[3/3] Registering pools...");
  const BATCH_SIZE = 100;

  for (let i = 0; i < uniquePools.length; i += BATCH_SIZE) {
    const batch = uniquePools.slice(i, i + BATCH_SIZE);
    const poolInfos = batch.map((p) => ({
      pool: p.pool,
      poolType: p.poolType,
      token0: p.token0,
      token1: p.token1,
      decimals0: p.decimals0,
      decimals1: p.decimals1,
      fee: p.fee,
      active: true,
    }));

    try {
      const tx = await flashBot.registerPoolBatch(poolInfos, { gasLimit: 5_000_000 });
      const receipt = await tx.wait();
      console.log(`  Batch ${Math.floor(i / BATCH_SIZE) + 1}: ${batch.length} pools registered (gas: ${receipt.gasUsed})`);
    } catch (e) {
      console.error(`  Batch ${Math.floor(i / BATCH_SIZE) + 1} FAILED: ${e.message}`);
    }
  }

  const finalCount = await flashBot.getPoolCount();
  console.log(`\n  Final pool count: ${finalCount}`);

  console.log("\n" + "=".repeat(60));
  console.log("  CONFIGURATION COMPLETE");
  console.log("=".repeat(60));
  console.log(`  Pools registered: ${finalCount}`);
  console.log(`  V2 factories:     ${V2_FACTORIES.length}`);
  console.log(`  V3 factories:     ${V3_FACTORIES.length}`);
  console.log("=".repeat(60));
}

main()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
