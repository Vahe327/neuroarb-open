package main

import (
	"fmt"
	"os"

	"google.golang.org/protobuf/proto"
	descriptorpb "google.golang.org/protobuf/types/descriptorpb"
)

func main() {
	strType := descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum()
	boolType := descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum()
	labelOpt := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	labelRep := descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()

	syntax := "proto3"
	pkg := "brain"
	goPackage := "internal/brain/brainpb"

	fd := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("flash_amount.proto"),
		Package: &pkg,
		Syntax:  &syntax,
		Options: &descriptorpb.FileOptions{
			GoPackage: &goPackage,
		},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("FlashAmountRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("chain"), Number: proto.Int32(1), Type: strType, Label: labelOpt, JsonName: proto.String("chain")},
					{Name: proto.String("type"), Number: proto.Int32(2), Type: strType, Label: labelOpt, JsonName: proto.String("type")},
					{Name: proto.String("spread_pct"), Number: proto.Int32(3), Type: strType, Label: labelOpt, JsonName: proto.String("spreadPct")},
					{Name: proto.String("liquidity_usd"), Number: proto.Int32(4), Type: strType, Label: labelOpt, JsonName: proto.String("liquidityUsd")},
					{Name: proto.String("estimated_profit_usd"), Number: proto.Int32(5), Type: strType, Label: labelOpt, JsonName: proto.String("estimatedProfitUsd")},
					{Name: proto.String("gas_price_gwei"), Number: proto.Int32(6), Type: strType, Label: labelOpt, JsonName: proto.String("gasPriceGwei")},
					{Name: proto.String("tokens"), Number: proto.Int32(7), Type: strType, Label: labelRep, JsonName: proto.String("tokens")},
					{Name: proto.String("dexes"), Number: proto.Int32(8), Type: strType, Label: labelRep, JsonName: proto.String("dexes")},
					{Name: proto.String("pool_reserve_usd"), Number: proto.Int32(9), Type: strType, Label: labelOpt, JsonName: proto.String("poolReserveUsd")},
					{Name: proto.String("max_flash_usd"), Number: proto.Int32(10), Type: strType, Label: labelOpt, JsonName: proto.String("maxFlashUsd")},
					{Name: proto.String("min_flash_usd"), Number: proto.Int32(11), Type: strType, Label: labelOpt, JsonName: proto.String("minFlashUsd")},
				},
			},
			{
				Name: proto.String("FlashAmountResponse"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("recommended_flash_usd"), Number: proto.Int32(1), Type: strType, Label: labelOpt, JsonName: proto.String("recommendedFlashUsd")},
					{Name: proto.String("confidence"), Number: proto.Int32(2), Type: strType, Label: labelOpt, JsonName: proto.String("confidence")},
					{Name: proto.String("fraction_pct"), Number: proto.Int32(3), Type: strType, Label: labelOpt, JsonName: proto.String("fractionPct")},
					{Name: proto.String("risk_score"), Number: proto.Int32(4), Type: strType, Label: labelOpt, JsonName: proto.String("riskScore")},
					{Name: proto.String("reasoning"), Number: proto.Int32(5), Type: strType, Label: labelOpt, JsonName: proto.String("reasoning")},
					{Name: proto.String("use_flash_loan"), Number: proto.Int32(6), Type: boolType, Label: labelOpt, JsonName: proto.String("useFlashLoan")},
				},
			},
		},
	}

	data, err := proto.Marshal(fd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal error: %v\n", err)
		os.Exit(1)
	}

	// Output as Go string literal
	fmt.Printf("const file_flash_amount_proto_rawDesc_gen = \"\" +\n")
	for i := 0; i < len(data); i += 16 {
		end := i + 16
		if end > len(data) {
			end = len(data)
		}
		fmt.Printf("\t\"")
		for _, b := range data[i:end] {
			fmt.Printf("\\x%02x", b)
		}
		fmt.Printf("\"")
		if end < len(data) {
			fmt.Printf(" +\n")
		} else {
			fmt.Printf("\n")
		}
	}
}
