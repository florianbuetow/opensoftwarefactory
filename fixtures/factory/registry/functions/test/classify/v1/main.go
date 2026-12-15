package main

import "factory/sdk"

type scoreDoc struct {
	Score int `json:"score"`
}

func Run(ctx sdk.Context) (sdk.Output, error) {
	var doc scoreDoc
	if err := ctx.JSON(&doc); err != nil {
		return sdk.Output{}, err
	}
	var threshold int
	if err := ctx.Param("threshold", &threshold); err != nil {
		return sdk.Output{}, err
	}
	return sdk.JSON(map[string]any{
		"passed":    doc.Score >= threshold,
		"score":     doc.Score,
		"threshold": threshold,
	})
}
