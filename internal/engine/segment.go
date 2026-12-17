package engine

import (
	"fmt"
	"strconv"
	"strings"
)

// PlanSegments 把 total 字节切成若干段。段数不超过连接数，段长不小于 minSeg。
func PlanSegments(total int64, connections int, minSeg int64) []Segment {
	if total <= 0 {
		return nil
	}
	if connections < 1 {
		connections = 1
	}
	connCount := int64(connections)
	if minSeg < 1 {
		minSeg = 1
	}
	maxBySize := total / minSeg
	if maxBySize < 1 {
		maxBySize = 1
	}
	count := connCount
	if count > maxBySize {
		count = maxBySize
	}
	if count < 1 {
		count = 1
	}
	segs := make([]Segment, 0, count)
	base := total / count
	for i := int64(0); i < count; i++ {
		begin := base * i
		end := begin + base - 1
		if i == count-1 {
			end = total - 1
		}
		segs = append(segs, Segment{Begin: begin, End: end})
	}
	return segs
}

// ParseContentRange 解析 "bytes start-end/total"（total 可为 *）。
func ParseContentRange(v string) (start, end, total int64, err error) {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "bytes ") {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range %q", v)
	}
	v = strings.TrimSpace(strings.TrimPrefix(v, "bytes "))
	parts := strings.SplitN(v, "/", 2)
	if len(parts) != 2 {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range %q", v)
	}
	rangePart := parts[0]
	totalPart := parts[1]
	if rangePart != "*" {
		ab := strings.SplitN(rangePart, "-", 2)
		if len(ab) != 2 {
			return 0, 0, 0, fmt.Errorf("invalid Content-Range %q", v)
		}
		start, err = strconv.ParseInt(ab[0], 10, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid Content-Range start: %w", err)
		}
		end, err = strconv.ParseInt(ab[1], 10, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid Content-Range end: %w", err)
		}
	}
	if totalPart != "*" {
		total, err = strconv.ParseInt(totalPart, 10, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid Content-Range total: %w", err)
		}
	}
	return start, end, total, nil
}

// ValidateRange 校验 206 响应的区间是否与请求一致。
func ValidateRange(reqStart, reqEnd int64, gotStart, gotEnd, gotTotal, wantTotal int64) error {
	if gotStart != reqStart {
		return fmt.Errorf("range start mismatch: requested %d, got %d", reqStart, gotStart)
	}
	if gotEnd > reqEnd {
		return fmt.Errorf("range end mismatch: requested %d, got %d", reqEnd, gotEnd)
	}
	if wantTotal > 0 && gotTotal > 0 && gotTotal != wantTotal {
		return fmt.Errorf("remote size changed: want %d, got %d", wantTotal, gotTotal)
	}
	return nil
}
