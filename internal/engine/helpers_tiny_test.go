package engine

import (
	"fmt"
	"strconv"
)

func fmtSscan(s string, out *int) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	*out = v
	return 1, nil
}

func fmtInt(n int) string { return fmt.Sprintf("%d", n) }
