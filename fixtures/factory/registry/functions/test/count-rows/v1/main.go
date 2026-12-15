package main

import (
	"bytes"
	"encoding/csv"
	"factory/sdk"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	data, err := ctx.File("report")
	if err != nil {
		return sdk.Output{}, err
	}
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil {
		return sdk.Output{}, err
	}
	return sdk.JSON(map[string]int{"rows": len(rows)})
}
