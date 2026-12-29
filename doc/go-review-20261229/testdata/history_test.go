package history

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ztrade/moon/live"
)

type reviewHistoryTransport struct{}

func (reviewHistoryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	const old = `[{"start":946684800,"open":100,"high":101,"low":99,"close":100,"volume":1}]`
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(old)), Header: http.Header{}, Request: req}, nil
}

func TestReviewOutOfRangeHistory(t *testing.T) {
	h := NewHTTP("http://history.invalid")
	h.Client.Transport = reviewHistoryTransport{}
	bars, err := h.Bars(context.Background(), live.LiveSymbol{Key: "ap"}, 60, 10)
	if err == nil && len(bars) > 0 {
		t.Fatalf("requested recent history, received bar from 2000 as successful warmup: %d", bars[0].Start)
	}
}
