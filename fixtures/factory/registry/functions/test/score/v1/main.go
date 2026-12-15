package main

import "factory/sdk"

type scoreInput struct {
	Critical int `json:"critical"`
	Warnings int `json:"warnings"`
}

func Run(ctx sdk.Context) (sdk.Output, error) {
	var in scoreInput
	if err := ctx.JSON(&in); err != nil {
		return sdk.Output{}, err
	}
	score := 100 - (in.Critical * 20) - (in.Warnings * 5)
	if score < 0 {
		score = 0
	}
	return sdk.JSON(map[string]int{"score": score})
}
