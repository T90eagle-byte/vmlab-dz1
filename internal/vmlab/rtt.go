package vmlab

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
)

const (
	rttNominalDelta = 50.0
	rttToleranceMS  = 10.0
)

// rttProvenance records what a control CSV cannot prove by itself. The file has
// no date, executor or fixed tolerance, so a report must not present the RTT as
// fully verified provenance.
const rttProvenance = "CSV без даты, исполнителя и записи о допуске; порядок и полнота проб проверены, происхождение не подтверждено"

type RTTSummary struct {
	ZeroMS, DelayMS, DeltaMS float64
	Pair                     string `json:",omitempty"`
	Order                    string `json:",omitempty"`
	Provenance               string `json:",omitempty"`
}

// controlRTT validates the approved P4 control file: one pair, the fixed order
// 0 ms then 25 ms, ten replies per mode in probe order, and a median difference
// inside the tolerance fixed by appendix A.3.
func controlRTT(source io.Reader) (RTTSummary, error) {
	var out RTTSummary
	records, err := csv.NewReader(source).ReadAll()
	if err != nil {
		return out, err
	}
	header := []string{"pair", "delay_ms", "reply_order", "icmp_seq", "rtt_ms"}
	if len(records) != 21 || !slices.Equal(records[0], header) {
		return out, errors.New("RTT source must contain one P4 pair with ten replies per delay")
	}
	samples := map[string][]float64{"0": {}, "25": {}}
	pair := records[1][0]
	for index, row := range records[1:] {
		if len(row) != len(header) {
			return out, errors.New("invalid P4 row")
		}
		expectedDelay := "0"
		if index >= 10 {
			expectedDelay = "25"
		}
		order, orderErr := strconv.Atoi(row[2])
		seq, seqErr := strconv.Atoi(row[3])
		rtt, rttErr := strconv.ParseFloat(row[4], 64)
		if row[0] == "" || row[0] != pair || row[1] != expectedDelay ||
			orderErr != nil || order != index%10+1 || seqErr != nil || seq != index%10+1 ||
			rttErr != nil || rtt < 0 || math.IsNaN(rtt) || math.IsInf(rtt, 0) {
			return out, fmt.Errorf("invalid P4 reply at row %d: expected %s ms in probe order", index+2, expectedDelay)
		}
		samples[expectedDelay] = append(samples[expectedDelay], rtt)
	}
	zero, delayed := median(samples["0"]), median(samples["25"])
	delta := delayed - zero
	if math.Abs(delta-rttNominalDelta) > rttToleranceMS {
		return out, fmt.Errorf("P4 median difference %.3f ms is outside %.0f ± %.0f ms", delta, rttNominalDelta, rttToleranceMS)
	}
	return RTTSummary{ZeroMS: zero, DelayMS: delayed, DeltaMS: delta, Pair: pair, Order: "0 → 25", Provenance: rttProvenance}, nil
}
