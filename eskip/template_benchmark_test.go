package eskip

import (
	"net/http"
	"testing"

	"github.com/zalando/skipper/filters/filtertest"
)

type benchmarkTemplateContext struct {
	*filtertest.Context
}

func (c *benchmarkTemplateContext) LookupTemplate(name string) string {
	if name == "custom.id" {
		return "456"
	}
	return ""
}

func BenchmarkTemplateApplyContext(b *testing.B) {
	ctx := &filtertest.Context{
		FRequest: &http.Request{Header: http.Header{"X-Foo": []string{"bar"}}},
		FParams:  map[string]string{"id": "123"},
	}
	custom := &benchmarkTemplateContext{Context: ctx}
	for _, tc := range []struct {
		name string
		text string
		ctx  TemplateContext
	}{
		{name: "ordinary", text: "${request.header.X-Foo}/${id}", ctx: ctx},
		{name: "custom-fallback", text: "${custom.id}", ctx: custom},
		{name: "custom-miss", text: "${missing}", ctx: custom},
	} {
		b.Run(tc.name, func(b *testing.B) {
			template := NewTemplate(tc.text)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				template.ApplyContext(tc.ctx)
			}
		})
	}
}
