package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/markusressel/polybar-addons/internal/util"
)

const (
	DiskStatsPath = "/proc/diskstats"

	// SectorSize see: https://stackoverflow.com/questions/37248948/how-to-get-disk-read-write-bytes-per-second-from-proc-in-programming-on-linux
	SectorSize = 512

	defaultRampMaxRead  = 100 * 1024 * 1024
	defaultRampMaxWrite = 90 * 1024 * 1024

	statsFileName = "polybar-disk-traffic.last"

	// Visually empty but occupies one cell (BRAILLE PATTERN BLANK, U+2800).
	rampEmpty = "⠀"
)

var (
	ramp         = [...]string{"▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"}
	mainDeviceRe = regexp.MustCompile(`^(sd[a-z]|vd[a-z]|xvd[a-z]|hd[a-z]|nvme\d+n\d+|mmcblk\d+)$`)

	rampMaxRead  = envInt64("POLYBAR_DISK_RAMP_READ_BPS", defaultRampMaxRead)
	rampMaxWrite = envInt64("POLYBAR_DISK_RAMP_WRITE_BPS", defaultRampMaxWrite)
)

func envInt64(name string, def int64) int64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// rampChar maps a rate in bytes/sec onto the ramp against a given max.
// Returns a visually empty character only when the rate is exactly zero.
func rampChar(rate, maxBytesPerSec float64) string {
	if rate <= 0 {
		return rampEmpty
	}
	if rate >= maxBytesPerSec {
		return ramp[len(ramp)-1]
	}
	idx := int((rate / maxBytesPerSec) * float64(len(ramp)-1))
	if idx > len(ramp)-1 {
		idx = len(ramp) - 1
	}
	return ramp[idx]
}

// statsFilePath returns a per-user private path for the last-stats snapshot.
// Prefers $XDG_RUNTIME_DIR (mode 0700) over the shared /tmp fallback.
func statsFilePath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, statsFileName)
	}
	return filepath.Join(os.TempDir(), statsFileName)
}

// Outputs the current disk IO
//
// Placeholders: %reads% %writes% %ramp_read% %ramp_write%
//
// Examples:
// > disk "%ramp_read%↑%reads% %ramp_write%↓%writes%"
// ▃↑   1.2MB/s ⠀↓   0.0 B/s
func main() {
	template := "%ramp_read%↑%reads% %ramp_write%↓%writes%"
	if len(os.Args) >= 2 {
		template = os.Args[1]
	}

	lastStats, lastTime, err := loadLastStats()
	if err != nil {
		// First run, or the snapshot is missing / corrupt: snapshot now,
		// print zeros. A write failure here is logged but cannot be
		// recovered from this run.
		if werr := updateLastStats(); werr != nil {
			fmt.Fprintf(os.Stderr, "disk-traffic: snapshot write failed: %v\n", werr)
		}
		fmt.Print(util.ReplacePlaceholders(template, emptyPlaceholders()))
		return
	}

	// Read /proc/diskstats exactly once for this run.
	currentText, err := readStatsFile(DiskStatsPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "disk-traffic: read %s: %v\n", DiskStatsPath, err)
		return
	}
	currentStats, err := parseStats(currentText)
	if err != nil {
		fmt.Fprintf(os.Stderr, "disk-traffic: parse %s: %v\n", DiskStatsPath, err)
		return
	}

	// Persist the snapshot we just read. Non-fatal: the rate computed
	// below is still real, just over a longer interval next run if the
	// write keeps failing.
	if err := writeStatsAtomically(statsFilePath(), currentText); err != nil {
		fmt.Fprintf(os.Stderr, "disk-traffic: snapshot write failed: %v\n", err)
	}

	lastTotalReads, lastTotalWrites := aggregate(getMainStats(lastStats))
	currTotalReads, currTotalWrites := aggregate(getMainStats(currentStats))

	elapsed := time.Since(lastTime)
	seconds := elapsed.Seconds()
	if seconds <= 0 {
		// No measurable interval: emit zeros rather than fabricating a
		// 1-second window that the formatted rate and ramp would disagree on.
		fmt.Print(util.ReplacePlaceholders(template, emptyPlaceholders()))
		return
	}

	readsSinceLast := currTotalReads - lastTotalReads
	writesSinceLast := currTotalWrites - lastTotalWrites
	if readsSinceLast < 0 {
		readsSinceLast = 0
	}
	if writesSinceLast < 0 {
		writesSinceLast = 0
	}

	placeholders := map[string]string{
		"reads":      util.FormatDataRate(readsSinceLast, elapsed),
		"writes":     util.FormatDataRate(writesSinceLast, elapsed),
		"ramp_read":  rampChar(float64(readsSinceLast)/seconds, float64(rampMaxRead)),
		"ramp_write": rampChar(float64(writesSinceLast)/seconds, float64(rampMaxWrite)),
	}
	fmt.Print(util.ReplacePlaceholders(template, placeholders))
}

func emptyPlaceholders() map[string]string {
	return map[string]string{
		"reads":      "0.0 B/s",
		"writes":     "0.0 B/s",
		"ramp_read":  rampEmpty,
		"ramp_write": rampEmpty,
	}
}

func loadLastStats() ([]StatItem, time.Time, error) {
	path := statsFilePath()
	finfo, err := os.Stat(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	text, err := readLastStatsText(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	stats, err := parseStats(text)
	if err != nil {
		return nil, time.Time{}, err
	}
	return stats, finfo.ModTime(), nil
}

func updateLastStats() error {
	text, err := readStatsFile(DiskStatsPath)
	if err != nil {
		return err
	}
	return writeStatsAtomically(statsFilePath(), text)
}

// readStatsFile reads /proc/diskstats (procfs: symlinks irrelevant).
func readStatsFile(path string) (string, error) {
	text, err := util.ReadTextFromFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}

// readLastStatsText reads the snapshot without following symlinks, so a
// pre-planted link in a shared fallback directory cannot redirect us to
// some other file.
func readLastStatsText(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// writeStatsAtomically writes text to path via a temp file + rename, so a
// crash mid-write cannot leave a truncated snapshot, and a pre-existing
// symlink at path is replaced rather than followed.
func writeStatsAtomically(path, text string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".polybar-disk-traffic-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op on success

	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func aggregate(stats []StatItem) (int64, int64) {
	var totalReads, totalWrites int64
	for _, stat := range stats {
		totalReads += stat.sectorsRead * SectorSize
		totalWrites += stat.sectorsWritten * SectorSize
	}
	return totalReads, totalWrites
}

// getMainStats filters out partition, dm-*, md*, loop*, zram*, etc. by
// allow-listing whole-disk names. The previous `minorNumber == 0 ||` rule
// double-counted every LVM/LUKS/RAID setup.
func getMainStats(stats []StatItem) []StatItem {
	var result []StatItem
	for _, stat := range stats {
		if mainDeviceRe.MatchString(stat.device.name) {
			result = append(result, stat)
		}
	}
	return result
}

type Device struct {
	majorNumber int64
	minorNumber int64
	name        string
}

// StatItem https://www.kernel.org/doc/Documentation/iostats.txt
type StatItem struct {
	device Device

	reads                 int64
	readsMerged           int64
	sectorsRead           int64
	timeMillisReads       int64
	writes                int64
	writesMerged          int64
	sectorsWritten        int64
	timeMillisWriting     int64
	inFlightIos           int64 // field 11: "I/Os currently in progress" (not IOPS)
	timeMillisIos         int64
	weightedTimeMillisIos int64
	discards              int64
	discardsMerged        int64
	sectorsDiscarded      int64
	timeMillisDiscarding  int64
}

func parseStats(stats string) ([]StatItem, error) {
	var items []StatItem
	for _, line := range strings.Split(stats, "\n") {
		fields := strings.Fields(line)
		// 14 mandatory fields (kernels >= 4.18 add 4 discard fields).
		// Old kernels must not be dropped wholesale.
		if len(fields) < 14 {
			continue
		}
		items = append(items, createStatItem(fields))
	}
	if len(items) == 0 {
		// Empty/garbage file: caller should treat this as "no snapshot",
		// not "all counters were zero".
		return nil, errors.New("no parseable diskstat entries")
	}
	return items, nil
}

func createStatItem(fields []string) StatItem {
	item := StatItem{
		device: Device{
			majorNumber: toIntOr0(fields[0]),
			minorNumber: toIntOr0(fields[1]),
			name:        fields[2],
		},
		reads:                 toIntOr0(fields[3]),
		readsMerged:           toIntOr0(fields[4]),
		sectorsRead:           toIntOr0(fields[5]),
		timeMillisReads:       toIntOr0(fields[6]),
		writes:                toIntOr0(fields[7]),
		writesMerged:          toIntOr0(fields[8]),
		sectorsWritten:        toIntOr0(fields[9]),
		timeMillisWriting:     toIntOr0(fields[10]),
		inFlightIos:           toIntOr0(fields[11]),
		timeMillisIos:         toIntOr0(fields[12]),
		weightedTimeMillisIos: toIntOr0(fields[13]),
	}
	if len(fields) >= 18 {
		item.discards = toIntOr0(fields[14])
		item.discardsMerged = toIntOr0(fields[15])
		item.sectorsDiscarded = toIntOr0(fields[16])
		item.timeMillisDiscarding = toIntOr0(fields[17])
	}
	return item
}

func toIntOr0(s string) int64 {
	value, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return value
}
