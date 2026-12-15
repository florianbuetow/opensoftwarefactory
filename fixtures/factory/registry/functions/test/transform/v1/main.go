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
	var prefix string
	_ = ctx.Param("prefix", &prefix)
	var upper bool
	_ = ctx.Param("upper", &upper)
	res := strings.TrimSpace(txt)
	if upper {
		res = strings.ToUpper(res)
	}
	return sdk.Text(prefix + res), nil
}
