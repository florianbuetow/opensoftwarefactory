package main

import (
	"errors"
	"factory/sdk"
	"strings"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	var mode string
	_ = ctx.Param("mode", &mode)
	switch mode {
	case "error":
		return sdk.Output{}, errors.New("intentional guest error")
	case "panic":
		panic("intentional guest panic")
	case "overflow":
		return sdk.Text(strings.Repeat("x", 3*1024*1024)), nil
	case "loop":
		var n int
		for {
			n++
			if n < 0 {
				break
			}
		}
		return sdk.Text("unreachable"), nil
	case "oom":
		var chunks [][]byte
		for i := 0; i < 128; i++ {
			b := make([]byte, 1024*1024)
			b[0] = byte(i)
			chunks = append(chunks, b)
		}
		return sdk.JSON(map[string]int{"chunks": len(chunks)})
	default:
		txt, err := ctx.Text()
		if err != nil {
			return sdk.Output{}, err
		}
		return sdk.JSON(map[string]string{"ok": txt})
	}
}
