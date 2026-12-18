package vmlab

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

type tcpRange struct {
	start, end uint32
}

type tcpDirection struct {
	synSeen, finSeen, finAcked bool
	isn, fin                   uint32
	data                       []tcpRange
}

// Convert to offsets relative to the first data byte. Unsigned subtraction
// handles a sequence number wrapping during the 10 MiB transfer.
func (d *tcpDirection) add(seq, length uint32, syn, fin bool) error {
	if syn {
		if d.synSeen && seq != d.isn {
			return fmt.Errorf("conflicting SYN sequence")
		}
		d.synSeen, d.isn = true, seq
		seq++
	}
	if !d.synSeen {
		return fmt.Errorf("missing SYN")
	}
	start := seq - d.isn - 1
	end := start + length
	if length > 0 {
		d.data = append(d.data, tcpRange{start, end})
	}
	if fin {
		if d.finSeen && d.fin != end {
			return fmt.Errorf("conflicting FIN sequence")
		}
		d.finSeen, d.fin = true, end
	}
	return nil
}

func (d *tcpDirection) complete() bool {
	if !d.finAcked || len(d.data) == 0 {
		return false
	}
	// Reordered and retransmitted segments must cover [0, FIN) without gaps.
	slices.SortFunc(d.data, func(a, b tcpRange) int { return cmp.Compare(a.start, b.start) })
	var end uint32
	for _, segment := range d.data {
		if segment.start > end || segment.end < segment.start {
			return false
		}
		end = max(end, segment.end)
	}
	return end == d.fin
}

type capturedFlow struct {
	synFrame       int
	synRow         string
	client, server tcpDirection
}

func (f *capturedFlow) packet(line string) error {
	fields := strings.Split(line, "\t")
	if len(fields) != 11 || fields[9] != fields[10] {
		return fmt.Errorf("malformed or truncated frame")
	}
	frame, err := strconv.Atoi(fields[0])
	if err != nil {
		return err
	}
	var values [4]uint32
	for i, field := range fields[5:9] {
		n, err := strconv.ParseUint(field, 0, 32)
		if err != nil {
			return err
		}
		values[i] = uint32(n)
	}
	seq, ack, length, flags := values[0], values[1], values[2], values[3]
	syn, hasAck, fin := flags&2 != 0, flags&16 != 0, flags&1 != 0
	src, dst := &f.client, &f.server
	if fields[1] == "10.20.20.20" {
		src, dst = dst, src
	}
	if syn {
		if src == &f.client && !hasAck && f.synFrame == 0 {
			f.synFrame, f.synRow = frame, strings.Join(fields[:6], "\t")
		}
		if src == &f.server && (!hasAck || !dst.synSeen || ack != dst.isn+1) {
			return fmt.Errorf("invalid SYN ACK")
		}
	}
	if err := src.add(seq, length, syn, fin); err != nil {
		return err
	}
	if hasAck && dst.finSeen && ack == dst.isn+dst.fin+2 {
		dst.finAcked = true
	}
	return nil
}

func readFlow(ctx context.Context, dir, point string, port int) (capturedFlow, error) {
	filter := fmt.Sprintf("(ip.src == 10.10.10.10 && tcp.srcport == %[1]d && ip.dst == 10.20.20.20 && tcp.dstport == 443) || "+
		"(ip.src == 10.20.20.20 && tcp.srcport == 443 && ip.dst == 10.10.10.10 && tcp.dstport == %[1]d)", port)
	data, err := analyzePCAP(ctx, localPath(dir, point+".pcap"), filter)
	var flow capturedFlow
	if err != nil {
		return flow, err
	}
	for line := range strings.Lines(string(data)) {
		if err := flow.packet(strings.TrimSpace(line)); err != nil {
			return flow, err
		}
	}
	return flow, nil
}

const tsharkTimeout = 5 * time.Minute

func tsharkArgs(path, filter string) []string {
	return []string{"-n", "-r", path, "-Y", filter, "-T", "fields",
		"-e", "frame.number", "-e", "ip.src", "-e", "tcp.srcport", "-e", "ip.dst", "-e", "tcp.dstport", "-e", "tcp.seq_raw",
		"-e", "tcp.ack_raw", "-e", "tcp.len", "-e", "tcp.flags", "-e", "frame.cap_len", "-e", "frame.len"}
}

func runTshark(ctx context.Context, path, filter string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, tsharkPath(), tsharkArgs(path, filter)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("tshark: %w: %s", ctx.Err(), detail)
		}
		return nil, fmt.Errorf("tshark: %w: %s", err, detail)
	}
	return data, nil
}

// analyzePCAP runs tshark under a deadline. TShark on Windows cannot open a
// file whose path exceeds the legacy MAX_PATH limit and reports it as missing;
// such a capture is analysed through a verified short-path copy so the original
// file and its published hash stay untouched.
func analyzePCAP(ctx context.Context, path, filter string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, tsharkTimeout)
	defer cancel()
	if runtime.GOOS == "windows" && len(path) >= 240 {
		return analyzePCAPCopy(ctx, path, filter)
	}
	return runTshark(ctx, path, filter)
}

func analyzePCAPCopy(ctx context.Context, path, filter string) ([]byte, error) {
	original, err := localArtifact("", path)
	if err != nil {
		return nil, err
	}
	source, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	temp, err := os.CreateTemp("", "vmlab-pcap-*.pcap")
	if err != nil {
		return nil, err
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, err := io.Copy(temp, source); err != nil {
		temp.Close()
		return nil, err
	}
	if err := temp.Close(); err != nil {
		return nil, err
	}
	copied, err := localArtifact("", name)
	if err != nil {
		return nil, err
	}
	if copied.Size != original.Size || copied.SHA256 != original.SHA256 {
		return nil, fmt.Errorf("short-path copy of %s does not match the original", path)
	}
	return runTshark(ctx, name, filter)
}
