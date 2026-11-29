package main

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/markusressel/polybar-addons/internal/util"
)

const (
	NetStatPath      = "/proc/net/dev"
	TmpStatsFilePath = "/dev/shm/network_traffic_last_state"
.
	RampMaxReceivedBytesPerSec    float64 = 60 * 1024 * 1024
	RampMaxTransmittedBytesPerSec float64 = 60 * 1024 * 1024

	// A state file older than this is treated as "no previous sample":
	// diffing against it would produce an average since boot (or since
	// polybar was last running), not a current rate.
	MaxSampleAge = time.Minute
)

var ramp = []string{"▁", "▂", "▃", "▄", "▅", "▆", "▇", "█"}

// Visually empty but occupies one cell (BRAILLE PATTERN BLANK, U+2800).
const rampEmpty = "⠀"

// Interfaces excluded from the aggregate: loopback and container/VM
// virtual bridges. Traffic on these inflates the "network" number
// without corresponding to real external traffic. Extend to taste.
var skippedInterfacePrefixes = []string{
	"docker", "veth", "br-", "virbr", "vmnet", "vboxnet",
	"cni", "flannel", "cali", "lxc",
}

func isSkippedInterface(name string) bool {
	if name == "lo" {
		return true
	}
	for _, p := range skippedInterfacePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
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
	t := rate / maxBytesPerSec
	return ramp[int(t*float64(len(ramp)-1))]
}

// Outputs the current network IO
//
// Placeholders: %received% %transmitted% %ramp_received% %ramp_transmitted%
//
// Examples:
// > network "%ramp_received%↓%received% %ramp_transmitted%↑%transmitted%"
// ▃↓   4.0KB/s ⠀↑   5.2KB/s
func main() {
	template := "%ramp_received%↓%received% %ramp_transmitted%↑%transmitted%"
	if len(os.Args) > 1 {
		template = os.Args[1]
	}

	// Hold an exclusive lock for the whole read-compute-write cycle so
	// that concurrent invocations (two bars, a manual run overlapping
	// the timer) cannot clobber each other's state file.
	lock, err := acquireLock()
	if err != nil {
		log.Printf("network: cannot lock state file: %v", err)
		fmt.Print("ERR")
		return
	}
	defer lock.Close()

	text, err := readStatsFile(NetStatPath)
	if err != nil {
		log.Printf("network: cannot read %s: %v", NetStatPath, err)
		fmt.Print("ERR")
		return
	}
	currentStats := parseStats(text)
	currRx, currTx := aggregate(currentStats)

	lastStats, lastTime, err := loadLastStats()
	if err != nil {
		log.Printf("network: cannot load previous sample: %v", err)
	}

	diff := time.Since(lastTime)

	// First run, unreadable state file, or a state file so old that
	// diffing against it would yield an average rather than a rate:
	// prime the state file and report zeros for this tick.
	if lastStats == nil || diff <= 0 || diff > MaxSampleAge {
		if err := updateLastStats(text); err != nil {
			log.Printf("network: cannot write state file: %v", err)
		}
		printZero(template)
		return
	}

	lastRx, lastTx := aggregate(lastStats)

	rx := currRx - lastRx
	tx := currTx - lastTx
	if rx < 0 {
		rx = 0
	}
	if tx < 0 {
		tx = 0
	}

	seconds := diff.Seconds()

	// Advance state only after a successful read + parse + compute, so
	// that a failure above does not silently consume this interval's
	// traffic (the state file is unchanged, and the next successful run
	// covers the whole gap).
	if err := updateLastStats(text); err != nil {
		log.Printf("network: cannot write state file: %v", err)
	}

	placeholders := map[string]string{
		"received":         util.FormatDataRate(rx, diff),
		"transmitted":      util.FormatDataRate(tx, diff),
		"ramp_received":    rampChar(float64(rx)/seconds, RampMaxReceivedBytesPerSec),
		"ramp_transmitted": rampChar(float64(tx)/seconds, RampMaxTransmittedBytesPerSec),
	}

	fmt.Print(util.ReplacePlaceholders(template, placeholders))
}

func printZero(template string) {
	placeholders := map[string]string{
		"received":         util.FormatDataRate(0, time.Second),
		"transmitted":      util.FormatDataRate(0, time.Second),
		"ramp_received":    rampEmpty,
		"ramp_transmitted": rampEmpty,
	}
	fmt.Print(util.ReplacePlaceholders(template, placeholders))
}

// acquireLock takes an exclusive flock on the state file for the whole
// lifetime of the returned handle. Concurrent invocations block until
// the previous one finishes, which is preferable to letting them race
// on the same file and produce garbage rates.
func acquireLock() (*os.File, error) {
	f, err := os.OpenFile(TmpStatsFilePath, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func loadLastStats() ([]StatItem, time.Time, error) {
	finfo, err := os.Stat(TmpStatsFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, time.Time{}, nil // first run: expected, not an error
		}
		return nil, time.Time{}, err
	}
	if finfo.Size() == 0 {
		return nil, time.Time{}, nil // just created by acquireLock, no sample yet
	}
	stats, err := getStats(TmpStatsFilePath)
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(stats) == 0 {
		return nil, time.Time{}, fmt.Errorf("no interfaces in state file")
	}
	return stats, finfo.ModTime(), nil
}

func updateLastStats(text string) error {
	return util.WriteTextToFile(text, TmpStatsFilePath)
}

func getStats(path string) ([]StatItem, error) {
	text, err := readStatsFile(path)
	if err != nil {
		return nil, err
	}
	return parseStats(text), nil
}

func aggregate(stats []StatItem) (int64, int64) {
	var totalReceived, totalTransmitted int64
	for _, stat := range stats {
		if isSkippedInterface(stat.device) {
			continue
		}
		totalReceived += stat.receiveBytes
		totalTransmitted += stat.transmitBytes
	}
	return totalReceived, totalTransmitted
}

// StatItem https://www.kernel.org/doc/html/latest/networking/statistics.html
type StatItem struct {
	device string

	receiveBytes      int64
	receivePackets    int64
	receiveErrors     int64
	receiveDrops      int64
	receiveFifo       int64
	receiveFrame      int64
	receiveCompressed int64
	receiveMulticast  int64

	transmitBytes      int64
	transmitPackets    int64
	transmitErrors     int64
	transmitDrops      int64
	transmitFifo       int64
	transmitColls      int64
	transmitCarrier    int64
	transmitCompressed int64
}

func parseStats(text string) []StatItem {
	var items []StatItem
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if i < 2 {
			// skip the two header lines
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 2 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		fields := strings.Fields(parts[1])
		if len(fields) < 16 {
			continue
		}
		items = append(items, createStatItem(name, fields))
	}
	return items
}

func readStatsFile(path string) (string, error) {
	text, err := util.ReadTextFromFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}

func createStatItem(name string, fields []string) StatItem {
	return StatItem{
		device:             name,
		receiveBytes:       toIntOr0(fields[0]),
		receivePackets:     toIntOr0(fields[1]),
		receiveErrors:      toIntOr0(fields[2]),
		receiveDrops:       toIntOr0(fields[3]),
		receiveFifo:        toIntOr0(fields[4]),
		receiveFrame:       toIntOr0(fields[5]),
		receiveCompressed:  toIntOr0(fields[6]),
		receiveMulticast:   toIntOr0(fields[7]),
		transmitBytes:      toIntOr0(fields[8]),
		transmitPackets:    toIntOr0(fields[9]),
		transmitErrors:     toIntOr0(fields[10]),
		transmitDrops:      toIntOr0(fields[11]),
		transmitFifo:       toIntOr0(fields[12]),
		transmitColls:      toIntOr0(fields[13]),
		transmitCarrier:    toIntOr0(fields[14]),
		transmitCompressed: toIntOr0(fields[15]),
	}
}

func toIntOr0(s string) int64 {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}
