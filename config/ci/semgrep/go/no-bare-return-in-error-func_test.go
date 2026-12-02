package test

import "errors"

func badNamedReturn(flag bool) (res int, err error) {
	if flag {
		err = errors.New("boom")
		// ruleid: go.no-bare-return-in-named-error
		return
	}
	return 1, nil
}

func goodNamedReturnWithDefer(flag bool) (res int, err error) {
	defer func() {
		if flag {
			// ok: go.no-bare-return-in-named-error
			return
		}
	}()
	return 1, nil
}

func goAsync(fn func()) { fn() }

func goodUnnamedReturnWithClosure(flag bool) (int, error) {
	goAsync(func() {
		if flag {
			// ok: go.no-bare-return-in-named-error
			return
		}
	})
	fn := func(x int) {
		if x == 0 {
			// ok: go.no-bare-return-in-named-error
			return
		}
	}
	fn(1)
	return 1, nil
}
