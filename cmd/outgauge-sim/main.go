// Command outgauge-sim sends fake BeamNG OutGauge packets (an engine revving
// through the gears) so loom can be developed without running the game.
//
//	go run ./cmd/outgauge-sim [-addr 127.0.0.1:4444] [-hz 60] [-duration 0]
package main

import (
	"encoding/binary"
	"flag"
	"log"
	"math"
	"net"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:4444", "OutGauge destination")
	hz := flag.Int("hz", 60, "packets per second")
	duration := flag.Duration("duration", 0, "stop after this long (0 = forever)")
	flag.Parse()

	conn, err := net.Dial("udp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("sending OutGauge to %s at %d Hz", *addr, *hz)

	start := time.Now()
	tick := time.NewTicker(time.Second / time.Duration(*hz))
	defer tick.Stop()
	buf := make([]byte, 96)
	le := binary.LittleEndian
	putF := func(off int, v float64) { le.PutUint32(buf[off:], math.Float32bits(float32(v))) }

	for range tick.C {
		t := time.Since(start).Seconds()
		if *duration > 0 && time.Since(start) > *duration {
			return
		}
		// 4 s per gear: rpm sweeps 2500 -> 7500, then shifts up; 5 gears.
		phase := math.Mod(t, 20)
		gear := int(phase/4) + 1
		frac := math.Mod(phase, 4) / 4
		rpm := 2500 + 5000*frac
		speed := float64(gear)*9 + frac*9 // m/s

		le.PutUint32(buf[0:], uint32(t*1000))
		copy(buf[4:8], "sim\x00")
		buf[10] = byte(gear + 1)
		putF(12, speed)
		putF(16, rpm)
		putF(20, 0.8*frac)                   // turbo bar
		putF(24, 85+5*math.Sin(t/10))        // water temp
		putF(28, 1-math.Mod(t/600, 1))       // fuel
		putF(32, 2+2*frac)                   // oil pressure
		putF(36, 95)                         // oil temp
		le.PutUint32(buf[40:], 1|1<<2|1<<10) // has shift, handbrake, abs
		var on uint32
		if rpm > 7000 {
			on |= 1 // shift light
		}
		le.PutUint32(buf[44:], on)
		putF(48, 1)
		putF(52, 0)
		putF(56, 0)
		conn.Write(buf)
	}
}
