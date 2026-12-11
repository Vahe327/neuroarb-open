/**
 * Compile FunC contracts to BOC using @ton-community/func-js
 *
 * Usage: npx ts-node compile.ts
 */

import { compileFunc } from "@ton-community/func-js";
import * as fs from "fs";
import * as path from "path";

async function main() {
    console.log("Compiling FunC contracts...\n");

    const stdlibPath = path.join(__dirname, "imports", "stdlib.fc");
    const stdlib = fs.readFileSync(stdlibPath, "utf-8");

    // Compile atomic_swap.fc
    console.log("[1/2] Compiling atomic_swap.fc...");
    const atomicSource = fs.readFileSync(path.join(__dirname, "atomic_swap.fc"), "utf-8");

    const atomicResult = await compileFunc({
        targets: ["atomic_swap.fc"],
        sources: {
            "imports/stdlib.fc": stdlib,
            "atomic_swap.fc": atomicSource,
        },
    });

    if (atomicResult.status === "error") {
        console.error("  ERROR:", atomicResult.message);
        process.exit(1);
    }

    fs.writeFileSync(
        path.join(__dirname, "atomic_swap.boc"),
        Buffer.from(atomicResult.codeBoc, "base64")
    );
    console.log("  OK -> atomic_swap.boc");

    // Compile multi_hop.fc
    console.log("[2/2] Compiling multi_hop.fc...");
    const multiHopSource = fs.readFileSync(path.join(__dirname, "multi_hop.fc"), "utf-8");

    const multiHopResult = await compileFunc({
        targets: ["multi_hop.fc"],
        sources: {
            "imports/stdlib.fc": stdlib,
            "multi_hop.fc": multiHopSource,
        },
    });

    if (multiHopResult.status === "error") {
        console.error("  ERROR:", multiHopResult.message);
        process.exit(1);
    }

    fs.writeFileSync(
        path.join(__dirname, "multi_hop.boc"),
        Buffer.from(multiHopResult.codeBoc, "base64")
    );
    console.log("  OK -> multi_hop.boc");

    console.log("\nDone! Both contracts compiled successfully.");
}

main().catch(console.error);
