package main

import (
	"factory/sdk"
	"strings"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	txt, err := ctx.Text()
	if err != nil {
		return sdk.Output{}, err
	}
	return sdk.JSON(map[string]string{"route": strings.TrimSpace(txt)})
}
