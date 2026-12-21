package proxy

import (
	"bytes"
	"testing"
)

func BenchmarkSSESplit(b *testing.B) {
	event := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"你好\"}}]}\n\n")
	for _, tc := range []struct {
		name string
		data []byte
		step int
		want int
	}{
		{"single", event, len(event), 1},
		{"batch", bytes.Repeat(event, 256), len(event) * 256, 256},
		{"fragmented", append(bytes.Repeat([]byte("x"), 64<<10), '\n', '\n'), 512, 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.data)))
			var s sseEventSplitter
			for b.Loop() {
				count := 0
				for i := 0; i < len(tc.data); i += tc.step {
					count += len(s.push(tc.data[i:min(i+tc.step, len(tc.data))]))
				}
				if count != tc.want || len(s.pending()) != 0 {
					b.Fatal("事件切分结果不符")
				}
			}
		})
	}
}
