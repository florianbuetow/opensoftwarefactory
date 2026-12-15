package main

import "factory/sdk"

func Run(ctx sdk.Context) (sdk.Output, error) {
	data, err := ctx.File("report")
	if err != nil {
		return sdk.Output{}, err
	}
	zeros := 0
	for _, b := range data {
		if b == 0 {
			zeros++
		}
	}
	var original map[string]any
	_ = ctx.JSON(&original)
	return sdk.JSON(map[string]any{
		"bytes":    len(data),
		"zeros":    zeros,
		"original": original,
	})
}
