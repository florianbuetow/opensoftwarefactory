package main

import "factory/sdk"

func Run(ctx sdk.Context) (sdk.Output, error) {
	inputs := ctx.Inputs()
	order := make([]string, 0, len(inputs))
	values := make([]string, 0, len(inputs))
	for _, in := range inputs {
		order = append(order, in.Source)
		values = append(values, in.Text())
	}
	return sdk.JSON(map[string]any{
		"order":  order,
		"values": values,
	})
}
