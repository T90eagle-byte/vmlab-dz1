package vmlab

import (
	"fmt"
	"strings"
	"testing"
)

func rttCSV(delays []int, rtts map[int][]float64) string {
	var data strings.Builder
	data.WriteString("pair,delay_ms,reply_order,icmp_seq,rtt_ms\n")
	for _, delay := range delays {
		for index, rtt := range rtts[delay] {
			fmt.Fprintf(&data, "1,%d,%d,%d,%v\n", delay, index+1, index+1, rtt)
		}
	}
	return data.String()
}

func TestControlRTTValidatesOrderCompletenessAndDelta(t *testing.T) {
	linear := func(from float64) []float64 {
		values := make([]float64, 10)
		for i := range values {
			values[i] = from + float64(i)
		}
		return values
	}
	valid := rttCSV([]int{0, 25}, map[int][]float64{0: linear(1), 25: linear(51)})
	values, err := controlRTT(strings.NewReader(valid))
	if err != nil {
		t.Fatal(err)
	}
	if values.ZeroMS != 5.5 || values.DelayMS != 55.5 || values.DeltaMS != 50 {
		t.Fatalf("got %+v", values)
	}
	if values.Pair != "1" || values.Order != "0 → 25" || values.Provenance == "" {
		t.Fatalf("provenance was not recorded: %+v", values)
	}

	duplicate := strings.Replace(valid, "1,25,10,10,60", "1,25,10,9,60", 1)
	if _, err := controlRTT(strings.NewReader(duplicate)); err == nil {
		t.Fatal("a duplicated reply must be rejected")
	}
	reordered := rttCSV([]int{25, 0}, map[int][]float64{0: linear(1), 25: linear(51)})
	if _, err := controlRTT(strings.NewReader(reordered)); err == nil {
		t.Fatal("the 25 ms mode must not precede the 0 ms mode")
	}
	zeroDelta := rttCSV([]int{0, 25}, map[int][]float64{0: linear(1), 25: linear(1)})
	if _, err := controlRTT(strings.NewReader(zeroDelta)); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("a zero median difference must be rejected, got %v", err)
	}
	badOrder := strings.Replace(valid, "1,0,2,2,2", "1,0,5,2,2", 1)
	if _, err := controlRTT(strings.NewReader(badOrder)); err == nil {
		t.Fatal("probe order must match reply order")
	}
}
