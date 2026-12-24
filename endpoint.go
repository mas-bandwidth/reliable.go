package reliable

import (
	"errors"
	"math"
)

// TransmitPacketFunction is called to send a packet: (id, sequence,
// packetData). The packet data is only valid for the duration of the call, so
// copy it if you need to keep it. It must not send packets on the same
// endpoint. To pass state to the callback, use a closure or a method value.
type TransmitPacketFunction func(id uint64, sequence uint16, packetData []byte)

// ProcessPacketFunction is called when a packet is received: (id, sequence,
// packetData). Return true to accept and ack the packet, false to reject it
// (rejected packets are not acked and may be processed again if they arrive
// again).
//
// packetData is the packet payload and may be zero-length, for example if a
// peer sends a header-only packet, so do not assume it is non-empty.
//
// The callback runs while the endpoint is processing the packet. Calling
// ReceivePacket re-entrantly on the same Endpoint from inside the callback is
// forbidden and corrupts the receive state. Acks carried by a packet rejected
// by the callback are discarded: returning false drops the packet's ack and
// ack bits along with the packet itself. A packet sent from inside the
// callback does not yet ack the packet being processed, because that packet is
// only recorded as received after the callback returns.
//
// The packet data is only valid for the duration of the call, so copy it if
// you need to keep it. To pass state to the callback, use a closure or a
// method value.
type ProcessPacketFunction func(id uint64, sequence uint16, packetData []byte) bool

// Config configures an Endpoint.
//
// Peers must agree on FragmentSize and use compatible MaxFragments limits.
// The sender splits a fragmented packet into len(packetData)/FragmentSize
// fragments rounded up, at most MaxPacketSize/FragmentSize rounded up. The
// receiver rejects counts above its own MaxFragments and checks payload sizes
// against its own FragmentSize: non-final fragments must match it exactly,
// and the final fragment must not exceed it.
//
// Update samples the oldest half of each packet buffer. SentPacketsBufferSize
// less than 2 yields no packet loss sample. A buffer size less than 4 yields
// no sample for the bandwidth figures it feeds: SentPacketsBufferSize feeds
// sent and acked bandwidth; ReceivedPacketsBufferSize feeds received bandwidth.
type Config struct {
	Name                      string // name of the endpoint. used in log output
	ID                        uint64 // id of the endpoint. passed to callbacks so shared callbacks can tell endpoints apart
	MaxPacketSize             int    // maximum packet size that can be sent or received (bytes)
	FragmentAbove             int    // packets larger than this many bytes are sent as fragments
	MaxFragments              int    // maximum number of fragments per-packet. 256 max. must cover MaxPacketSize / FragmentSize
	FragmentSize              int    // size of each fragment (bytes)
	AckBufferSize             int    // maximum number of acks buffered between calls to Endpoint.ClearAcks
	SentPacketsBufferSize     int    // number of sent packets tracked for acks, packet loss and bandwidth stats
	ReceivedPacketsBufferSize int    // number of received packets tracked. also the window for stale and duplicate packet rejection
	// FragmentReassemblyBufferSize sets the reassembly window, rounded up to a
	// power of two. It bounds the per-endpoint reassembly packet buffers to
	// N * (9 + MaxFragments * FragmentSize) bytes,
	// where N is FragmentReassemblyBufferSize rounded up to a power of two.
	FragmentReassemblyBufferSize int
	RTTSmoothingFactor           float64                // exponential smoothing factor for the rtt moving average
	RTTHistorySize               int                    // number of rtt samples kept for min/max/avg rtt and jitter
	PacketLossSmoothingFactor    float64                // exponential smoothing factor for packet loss
	BandwidthSmoothingFactor     float64                // exponential smoothing factor for bandwidth
	PacketHeaderSize             int                    // assumed network header overhead per-packet, used only for bandwidth stats. 28 = IPv4 + UDP
	TransmitPacketFunction       TransmitPacketFunction // called to send a packet
	ProcessPacketFunction        ProcessPacketFunction  // called when a packet is received
}

// DefaultConfig returns a config with sensible defaults for a client/server
// game exchanging packets at 60HZ.
func DefaultConfig() Config {
	return Config{
		Name:                         "endpoint",
		MaxPacketSize:                16 * 1024,
		FragmentAbove:                1024,
		MaxFragments:                 16,
		FragmentSize:                 1024,
		AckBufferSize:                256,
		SentPacketsBufferSize:        256,
		ReceivedPacketsBufferSize:    256,
		FragmentReassemblyBufferSize: 64,
		RTTSmoothingFactor:           0.0025,
		RTTHistorySize:               512,
		PacketLossSmoothingFactor:    0.1,
		BandwidthSmoothingFactor:     0.1,
		PacketHeaderSize:             28, // note: UDP over IPv4 = 20 + 8 bytes, UDP over IPv6 = 40 + 8 bytes
	}
}

type sentPacketData struct {
	time        float64
	acked       bool
	packetBytes uint32
}

type receivedPacketData struct {
	time        float64
	packetBytes uint32
}

// fragmentReassemblyData tracks a packet being reassembled from fragments.
// (The C struct also carries sequence, ack and ack_bits fields, but they are
// never read in either implementation, so the port drops them.)
type fragmentReassemblyData struct {
	numFragmentsReceived int
	numFragmentsTotal    int
	packetData           []byte
	packetBytes          int
	packetHeaderBytes    int
	fragmentReceived     [256]bool
}

// fragmentReassemblyCleanup drops the reference to the reassembly packet
// buffer so it can be garbage collected.
func fragmentReassemblyCleanup(reassemblyData *fragmentReassemblyData) {
	*reassemblyData = fragmentReassemblyData{}
}

// Endpoint is one side of a connection: a client has one, a server has one
// per client slot. Endpoints are not thread safe: use one endpoint per
// goroutine or protect each endpoint with your own lock.
type Endpoint struct {
	config                Config
	time                  float64
	rtt                   float64
	rttMin                float64
	rttMax                float64
	rttAvg                float64
	jitterAvgVsMinRTT     float64
	jitterMaxVsMinRTT     float64
	jitterStddevVsAvgRTT  float64
	packetLoss            float64
	sentBandwidthKbps     float64
	receivedBandwidthKbps float64
	ackedBandwidthKbps    float64
	acks                  []uint16
	sequence              uint16
	rttHistoryBuffer      []float64
	transmitBuffer        []byte
	sentPackets           *sequenceBuffer[sentPacketData]
	receivedPackets       *sequenceBuffer[receivedPacketData]
	fragmentReassembly    *sequenceBuffer[fragmentReassemblyData]
	counters              [NumCounters]uint64
}

// NewEndpoint creates an endpoint. The time is your current time in seconds.
func NewEndpoint(config *Config, time float64) (*Endpoint, error) {
	if config == nil {
		return nil, errors.New("reliable: config must not be nil")
	}
	if config.MaxPacketSize <= 0 {
		return nil, errors.New("reliable: max packet size must be positive")
	}
	if config.FragmentAbove <= 0 {
		return nil, errors.New("reliable: fragment above must be positive")
	}
	if config.MaxFragments <= 0 || config.MaxFragments > 256 {
		return nil, errors.New("reliable: max fragments must be in [1,256]")
	}
	if config.FragmentSize <= 0 {
		return nil, errors.New("reliable: fragment size must be positive")
	}
	if config.AckBufferSize <= 0 {
		return nil, errors.New("reliable: ack buffer size must be positive")
	}
	if config.SentPacketsBufferSize <= 0 || config.SentPacketsBufferSize > 16384 {
		return nil, errors.New("reliable: sent packets buffer size must be in [1,16384]")
	}
	if config.ReceivedPacketsBufferSize <= 0 || config.ReceivedPacketsBufferSize > 16384 {
		return nil, errors.New("reliable: received packets buffer size must be in [1,16384]")
	}
	if config.FragmentReassemblyBufferSize <= 0 || config.FragmentReassemblyBufferSize > 16384 {
		return nil, errors.New("reliable: fragment reassembly buffer size must be in [1,16384]")
	}
	if config.RTTHistorySize <= 0 {
		return nil, errors.New("reliable: rtt history size must be positive")
	}
	if math.IsNaN(config.RTTSmoothingFactor) || config.RTTSmoothingFactor < 0.0 || config.RTTSmoothingFactor > 1.0 {
		return nil, errors.New("reliable: rtt smoothing factor must be in [0,1]")
	}
	if math.IsNaN(config.PacketLossSmoothingFactor) || config.PacketLossSmoothingFactor < 0.0 || config.PacketLossSmoothingFactor > 1.0 {
		return nil, errors.New("reliable: packet loss smoothing factor must be in [0,1]")
	}
	if math.IsNaN(config.BandwidthSmoothingFactor) || config.BandwidthSmoothingFactor < 0.0 || config.BandwidthSmoothingFactor > 1.0 {
		return nil, errors.New("reliable: bandwidth smoothing factor must be in [0,1]")
	}
	if config.TransmitPacketFunction == nil {
		return nil, errors.New("reliable: transmit packet function must not be nil")
	}
	if config.ProcessPacketFunction == nil {
		return nil, errors.New("reliable: process packet function must not be nil")
	}
	if config.FragmentAbove > config.MaxPacketSize {
		return nil, errors.New("reliable: fragment above must not exceed max packet size")
	}
	// max_fragments * fragment_size must cover max_packet_size. Both values are
	// positive here, so the division form avoids overflowing a product.
	maxInt := int(^uint(0) >> 1)
	if config.MaxFragments <= (config.MaxPacketSize-1)/config.FragmentSize {
		return nil, errors.New("reliable: max fragments times fragment size must cover max packet size")
	}
	if config.MaxFragments > (maxInt-MaxPacketHeaderBytes)/config.FragmentSize {
		return nil, errors.New("reliable: max fragments times fragment size does not fit in a packet length")
	}
	if config.MaxPacketSize > maxInt-MaxPacketHeaderBytes-FragmentHeaderBytes {
		return nil, errors.New("reliable: max packet size is too large for the receive length check")
	}
	if config.FragmentSize > maxInt-FragmentHeaderBytes-MaxPacketHeaderBytes {
		return nil, errors.New("reliable: fragment size is too large for the transmit buffer")
	}
	if config.PacketHeaderSize < 0 {
		return nil, errors.New("reliable: packet header size must not be negative")
	}
	if config.PacketHeaderSize > maxInt-config.MaxPacketSize-MaxPacketHeaderBytes-FragmentHeaderBytes {
		return nil, errors.New("reliable: packet header size plus max packet size does not fit a packet length")
	}

	endpoint := &Endpoint{
		config: *config,
		time:   time,
	}

	endpoint.acks = make([]uint16, 0, config.AckBufferSize)

	endpoint.sentPackets = newSequenceBuffer[sentPacketData](config.SentPacketsBufferSize)
	endpoint.receivedPackets = newSequenceBuffer[receivedPacketData](config.ReceivedPacketsBufferSize)
	endpoint.fragmentReassembly = newSequenceBuffer[fragmentReassemblyData](config.FragmentReassemblyBufferSize)

	endpoint.rttHistoryBuffer = make([]float64, config.RTTHistorySize)
	for i := range endpoint.rttHistoryBuffer {
		endpoint.rttHistoryBuffer[i] = -1.0
	}

	// scratch buffer for outgoing packets, so the send path doesn't allocate. sized for whichever is larger: a regular packet or a fragment

	transmitBufferSize := config.MaxPacketSize + MaxPacketHeaderBytes
	fragmentTransmitBufferSize := FragmentHeaderBytes + MaxPacketHeaderBytes + config.FragmentSize
	if fragmentTransmitBufferSize > transmitBufferSize {
		transmitBufferSize = fragmentTransmitBufferSize
	}

	endpoint.transmitBuffer = make([]byte, transmitBufferSize)

	return endpoint, nil
}

// NextPacketSequence returns the sequence number the next sent packet will
// have. Use it to map acked sequence numbers back to the contents of packets
// you sent.
func (endpoint *Endpoint) NextPacketSequence() uint16 {
	return endpoint.sequence
}

// SendPacket sends a packet. The packet is handed to the transmit packet
// callback, split into fragments first if larger than config.FragmentAbove.
func (endpoint *Endpoint) SendPacket(packetData []byte) {
	packetBytes := len(packetData)

	if packetBytes == 0 {
		panic("reliable: packet data must not be empty")
	}

	if packetBytes > endpoint.config.MaxPacketSize {
		if errorLogging() {
			logPrintf(LogLevelError, "[%s] packet too large to send. packet is %d bytes, maximum is %d\n",
				endpoint.config.Name, packetBytes, endpoint.config.MaxPacketSize)
		}
		endpoint.counters[CounterNumPacketsTooLargeToSend]++
		return
	}

	sequence := endpoint.sequence
	endpoint.sequence++

	ack, ackBits := endpoint.receivedPackets.generateAckBits()

	if debugLogging() {
		logPrintf(LogLevelDebug, "[%s] sending packet %d\n", endpoint.config.Name, sequence)
	}

	sentPacket := endpoint.sentPackets.insert(sequence)

	sentPacket.time = endpoint.time
	sentPacket.packetBytes = uint32(endpoint.config.PacketHeaderSize + packetBytes)
	sentPacket.acked = false

	if packetBytes <= endpoint.config.FragmentAbove {
		// regular packet

		if debugLogging() {
			logPrintf(LogLevelDebug, "[%s] sending packet %d without fragmentation\n", endpoint.config.Name, sequence)
		}

		transmitPacketData := endpoint.transmitBuffer

		packetHeaderBytes := writePacketHeader(transmitPacketData, sequence, ack, ackBits)

		copy(transmitPacketData[packetHeaderBytes:], packetData)

		endpoint.config.TransmitPacketFunction(endpoint.config.ID, sequence, transmitPacketData[:packetHeaderBytes+packetBytes:packetHeaderBytes+packetBytes])
	} else {
		// fragmented packet

		var packetHeader [MaxPacketHeaderBytes]byte

		packetHeaderBytes := writePacketHeader(packetHeader[:], sequence, ack, ackBits)

		numFragments := packetBytes / endpoint.config.FragmentSize
		if packetBytes%endpoint.config.FragmentSize != 0 {
			numFragments++
		}

		if debugLogging() {
			logPrintf(LogLevelDebug, "[%s] sending packet %d as %d fragments\n", endpoint.config.Name, sequence, numFragments)
		}

		fragmentPacketData := endpoint.transmitBuffer

		q := 0
		end := packetBytes

		for fragmentID := range numFragments {
			p := 0

			fragmentPacketData[p] = 1
			p++
			fragmentPacketData[p] = byte(sequence)
			fragmentPacketData[p+1] = byte(sequence >> 8)
			p += 2
			fragmentPacketData[p] = byte(fragmentID)
			p++
			fragmentPacketData[p] = byte(numFragments - 1)
			p++

			if fragmentID == 0 {
				copy(fragmentPacketData[p:], packetHeader[:packetHeaderBytes])
				p += packetHeaderBytes
			}

			bytesToCopy := endpoint.config.FragmentSize
			if q+bytesToCopy > end {
				bytesToCopy = end - q
			}

			copy(fragmentPacketData[p:], packetData[q:q+bytesToCopy])

			p += bytesToCopy
			q += bytesToCopy

			endpoint.config.TransmitPacketFunction(endpoint.config.ID, sequence, fragmentPacketData[:p:p])

			endpoint.counters[CounterNumFragmentsSent]++
		}
	}

	endpoint.counters[CounterNumPacketsSent]++
}

// storeFragmentData copies a fragment payload into the reassembly buffer.
// Fragment 0 also carries the packet header, which is re-encoded canonically
// just before the start of the packet payload so the reassembled packet can be
// fed back through ReceivePacket.
func (endpoint *Endpoint) storeFragmentData(reassemblyData *fragmentReassemblyData, sequence uint16, ack uint16, ackBits uint32, fragmentID int, fragmentSize int, fragmentData []byte) bool {
	fragmentBytes := len(fragmentData)

	if fragmentID == 0 {
		var packetHeader [MaxPacketHeaderBytes]byte

		reassemblyData.packetHeaderBytes = writePacketHeader(packetHeader[:], sequence, ack, ackBits)

		copy(reassemblyData.packetData[MaxPacketHeaderBytes-reassemblyData.packetHeaderBytes:], packetHeader[:reassemblyData.packetHeaderBytes])

		fragmentData = fragmentData[reassemblyData.packetHeaderBytes:]
		fragmentBytes -= reassemblyData.packetHeaderBytes
	}

	if fragmentID == reassemblyData.numFragmentsTotal-1 {
		reassemblyData.packetBytes = (reassemblyData.numFragmentsTotal-1)*fragmentSize + fragmentBytes
	}

	offset := MaxPacketHeaderBytes + fragmentID*fragmentSize
	endOffset := offset + fragmentBytes
	maxSize := MaxPacketHeaderBytes + reassemblyData.numFragmentsTotal*fragmentSize

	if fragmentBytes < 0 || endOffset > maxSize {
		if debugLogging() {
			logPrintf(LogLevelDebug, "[reliable] invalid fragment size %d (would write past %d/%d)\n", fragmentBytes, endOffset, maxSize)
		}
		return false
	}

	copy(reassemblyData.packetData[offset:], fragmentData[:fragmentBytes])

	return true
}

// ReceivePacket processes a packet received from your socket. Valid packets
// are passed to the process packet callback. Stale and duplicate packets are
// dropped.
func (endpoint *Endpoint) ReceivePacket(packetData []byte) {
	packetBytes := len(packetData)

	if packetBytes == 0 {
		if debugLogging() {
			logPrintf(LogLevelDebug, "[%s] ignoring empty packet\n", endpoint.config.Name)
		}
		endpoint.counters[CounterNumPacketsInvalid]++
		return
	}

	if packetBytes > endpoint.config.MaxPacketSize+MaxPacketHeaderBytes+FragmentHeaderBytes {
		if debugLogging() {
			logPrintf(LogLevelDebug, "[%s] packet too large to receive. packet is at least %d bytes, maximum is %d\n",
				endpoint.config.Name, packetBytes-(MaxPacketHeaderBytes+FragmentHeaderBytes), endpoint.config.MaxPacketSize)
		}
		endpoint.counters[CounterNumPacketsTooLargeToReceive]++
		return
	}

	prefixByte := packetData[0]

	if (prefixByte & 1) == 0 {
		// regular packet

		endpoint.counters[CounterNumPacketsReceived]++

		sequence, ack, ackBits, packetHeaderBytes := readPacketHeader(endpoint.config.Name, packetData)
		if packetHeaderBytes < 0 {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] ignoring invalid packet. could not read packet header\n", endpoint.config.Name)
			}
			endpoint.counters[CounterNumPacketsInvalid]++
			return
		}

		packetPayloadBytes := packetBytes - packetHeaderBytes

		if packetPayloadBytes > endpoint.config.MaxPacketSize {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] packet too large to receive. packet is at %d bytes, maximum is %d\n",
					endpoint.config.Name, packetPayloadBytes, endpoint.config.MaxPacketSize)
			}
			endpoint.counters[CounterNumPacketsTooLargeToReceive]++
			return
		}

		if !endpoint.receivedPackets.testInsert(sequence) {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] ignoring stale packet %d\n", endpoint.config.Name, sequence)
			}
			endpoint.counters[CounterNumPacketsStale]++
			return
		}

		if endpoint.receivedPackets.exists(sequence) {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] ignoring duplicate packet %d\n", endpoint.config.Name, sequence)
			}
			endpoint.counters[CounterNumPacketsDuplicate]++
			return
		}

		if debugLogging() {
			logPrintf(LogLevelDebug, "[%s] processing packet %d\n", endpoint.config.Name, sequence)
		}

		if endpoint.config.ProcessPacketFunction(endpoint.config.ID, sequence, packetData[packetHeaderBytes:packetBytes:packetBytes]) {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] process packet %d successful\n", endpoint.config.Name, sequence)
			}

			receivedPacket := endpoint.receivedPackets.insert(sequence)

			endpoint.fragmentReassembly.advanceWithCleanup(sequence, fragmentReassemblyCleanup)

			receivedPacket.time = endpoint.time
			receivedPacket.packetBytes = uint32(endpoint.config.PacketHeaderSize + packetBytes)

			for i := range 32 {
				if ackBits&1 != 0 {
					ackSequence := ack - uint16(i)

					sentPacket := endpoint.sentPackets.find(ackSequence)

					if sentPacket != nil && !sentPacket.acked {
						if len(endpoint.acks) < endpoint.config.AckBufferSize {
							if debugLogging() {
								logPrintf(LogLevelDebug, "[%s] acked packet %d\n", endpoint.config.Name, ackSequence)
							}
							endpoint.acks = append(endpoint.acks, ackSequence)
							endpoint.counters[CounterNumPacketsAcked]++
							sentPacket.acked = true

							rtt := (endpoint.time - sentPacket.time) * 1000.0

							if rtt < 0 {
								rtt = 0
							}

							index := int(ackSequence) % endpoint.config.RTTHistorySize

							endpoint.rttHistoryBuffer[index] = rtt

							if (endpoint.rtt == 0.0 && rtt > 0.0) || math.Abs(endpoint.rtt-rtt) < 0.00001 {
								endpoint.rtt = rtt
							} else {
								endpoint.rtt += (rtt - endpoint.rtt) * endpoint.config.RTTSmoothingFactor
							}
						} else {
							if errorLogging() {
								logPrintf(LogLevelError, "[%s] ack buffer is full. dropped ack for packet %d. make sure you call Endpoint.ClearAcks\n",
									endpoint.config.Name, ackSequence)
							}
						}
					}
				}
				ackBits >>= 1
			}
		} else {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] process packet failed\n", endpoint.config.Name)
			}
		}
	} else {
		// fragment packet

		fragmentID, numFragments, sequence, ack, ackBits, fragmentHeaderBytes := readFragmentHeader(endpoint.config.Name, packetData, endpoint.config.MaxFragments, endpoint.config.FragmentSize)

		if fragmentHeaderBytes < 0 {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] ignoring invalid fragment. could not read fragment header\n", endpoint.config.Name)
			}
			endpoint.counters[CounterNumFragmentsInvalid]++
			return
		}

		if endpoint.receivedPackets.exists(sequence) {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] ignoring fragment %d of packet %d. packet already received\n",
					endpoint.config.Name, fragmentID, sequence)
			}
			return
		}

		if !endpoint.receivedPackets.testInsert(sequence) {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] ignoring stale fragment %d of packet %d\n",
					endpoint.config.Name, fragmentID, sequence)
			}
			endpoint.counters[CounterNumFragmentsInvalid]++
			return
		}

		reassemblyData := endpoint.fragmentReassembly.find(sequence)

		if reassemblyData == nil {
			reassemblyData = endpoint.fragmentReassembly.insertWithCleanup(sequence, fragmentReassemblyCleanup)

			if reassemblyData == nil {
				if debugLogging() {
					logPrintf(LogLevelDebug, "[%s] ignoring invalid fragment. could not insert in reassembly buffer (stale)\n", endpoint.config.Name)
				}
				endpoint.counters[CounterNumFragmentsInvalid]++
				return
			}

			// the received-packets window moves when the reassembled packet is accepted,
			// on the regular receive path below (see the regular packet branch).

			packetBufferSize := MaxPacketHeaderBytes + numFragments*endpoint.config.FragmentSize

			reassemblyData.numFragmentsReceived = 0
			reassemblyData.numFragmentsTotal = numFragments
			reassemblyData.packetData = make([]byte, packetBufferSize)
			reassemblyData.packetBytes = 0
			reassemblyData.packetHeaderBytes = 0
			reassemblyData.fragmentReceived = [256]bool{}
		}

		if numFragments != reassemblyData.numFragmentsTotal {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] ignoring invalid fragment. fragment count mismatch. expected %d, got %d\n",
					endpoint.config.Name, reassemblyData.numFragmentsTotal, numFragments)
			}
			endpoint.counters[CounterNumFragmentsInvalid]++
			return
		}

		if reassemblyData.fragmentReceived[fragmentID] {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] ignoring fragment %d of packet %d. fragment already received\n",
					endpoint.config.Name, fragmentID, sequence)
			}
			return
		}

		if debugLogging() {
			logPrintf(LogLevelDebug, "[%s] received fragment %d of packet %d (%d/%d)\n",
				endpoint.config.Name, fragmentID, sequence, reassemblyData.numFragmentsReceived+1, numFragments)
		}

		if !endpoint.storeFragmentData(reassemblyData, sequence, ack, ackBits, fragmentID, endpoint.config.FragmentSize, packetData[fragmentHeaderBytes:]) {
			if errorLogging() {
				logPrintf(LogLevelError, "[%s] ignoring fragment %d of packet %d. could not store fragment data\n",
					endpoint.config.Name, fragmentID, sequence)
			}
			endpoint.counters[CounterNumFragmentsInvalid]++
			return
		}

		reassemblyData.numFragmentsReceived++
		reassemblyData.fragmentReceived[fragmentID] = true

		if reassemblyData.numFragmentsReceived == reassemblyData.numFragmentsTotal {
			if debugLogging() {
				logPrintf(LogLevelDebug, "[%s] completed reassembly of packet %d\n", endpoint.config.Name, sequence)
			}

			start := MaxPacketHeaderBytes - reassemblyData.packetHeaderBytes
			finish := MaxPacketHeaderBytes + reassemblyData.packetBytes

			endpoint.ReceivePacket(reassemblyData.packetData[start:finish])

			endpoint.fragmentReassembly.removeWithCleanup(sequence, fragmentReassemblyCleanup)
		}

		endpoint.counters[CounterNumFragmentsReceived]++
	}
}

// Acks returns the sequence numbers of sent packets acked since the last call
// to ClearAcks. The returned slice aliases internal storage and is only valid
// until the next call to ClearAcks or Reset.
func (endpoint *Endpoint) Acks() []uint16 {
	return endpoint.acks
}

// ClearAcks clears the ack array. Call this once per-frame after processing
// acks. If you don't, the ack buffer fills up and new acks are dropped.
func (endpoint *Endpoint) ClearAcks() {
	endpoint.acks = endpoint.acks[:0]
}

// Reset resets the endpoint to its initial state: acks, counters, sequence
// number and all tracking buffers are cleared.
func (endpoint *Endpoint) Reset() {
	endpoint.acks = endpoint.acks[:0]
	endpoint.sequence = 0

	endpoint.rtt = 0.0
	endpoint.rttMin = 0.0
	endpoint.rttMax = 0.0
	endpoint.rttAvg = 0.0
	endpoint.jitterAvgVsMinRTT = 0.0
	endpoint.jitterStddevVsAvgRTT = 0.0
	endpoint.jitterMaxVsMinRTT = 0.0
	endpoint.packetLoss = 0.0
	endpoint.sentBandwidthKbps = 0.0
	endpoint.receivedBandwidthKbps = 0.0
	endpoint.ackedBandwidthKbps = 0.0

	for i := range endpoint.rttHistoryBuffer {
		endpoint.rttHistoryBuffer[i] = -1.0
	}

	endpoint.counters = [NumCounters]uint64{}

	for i := range endpoint.fragmentReassembly.numEntries {
		reassemblyData := endpoint.fragmentReassembly.atIndex(i)

		if reassemblyData != nil && reassemblyData.packetData != nil {
			reassemblyData.packetData = nil
		}
	}

	endpoint.sentPackets.reset()
	endpoint.receivedPackets.reset()
	endpoint.fragmentReassembly.reset()
}

// Update updates rtt, jitter, packet loss and bandwidth stats. Call once
// per-frame with the current time in seconds. time must be monotonically
// non-decreasing: passing a value earlier than a previous call (or earlier
// than the time passed to NewEndpoint or used to process a packet since the
// last call) yields invalid rtt and bandwidth figures.
func (endpoint *Endpoint) Update(time float64) {
	endpoint.time = time

	// calculate min and max rtt
	{
		minRTT := math.MaxFloat64
		maxRTT := 0.0
		sumRTT := 0.0
		count := 0
		for _, rtt := range endpoint.rttHistoryBuffer {
			if rtt >= 0.0 {
				if rtt < minRTT {
					minRTT = rtt
				}
				if rtt > maxRTT {
					maxRTT = rtt
				}
				sumRTT += rtt
				count++
			}
		}
		if count == 0 {
			minRTT = 0.0
		}
		endpoint.rttMin = minRTT
		endpoint.rttMax = maxRTT
		if count > 0 {
			endpoint.rttAvg = sumRTT / float64(count)
		} else {
			endpoint.rttAvg = 0.0
		}
	}

	// calculate average jitter vs. min rtt
	{
		sum := 0.0
		count := 0
		for _, rtt := range endpoint.rttHistoryBuffer {
			if rtt >= 0.0 {
				sum += rtt - endpoint.rttMin
				count++
			}
		}
		if count > 0 {
			endpoint.jitterAvgVsMinRTT = sum / float64(count)
		} else {
			endpoint.jitterAvgVsMinRTT = 0.0
		}
	}

	// calculate max jitter vs. min rtt
	{
		maxJitter := 0.0
		for _, rtt := range endpoint.rttHistoryBuffer {
			if rtt >= 0.0 {
				difference := rtt - endpoint.rttMin
				if difference > maxJitter {
					maxJitter = difference
				}
			}
		}
		endpoint.jitterMaxVsMinRTT = maxJitter
	}

	// calculate stddev jitter vs. avg rtt
	{
		sum := 0.0
		count := 0
		for _, rtt := range endpoint.rttHistoryBuffer {
			if rtt >= 0.0 {
				deviation := rtt - endpoint.rttAvg
				sum += deviation * deviation
				count++
			}
		}
		if count > 0 {
			endpoint.jitterStddevVsAvgRTT = math.Sqrt(sum / float64(count))
		} else {
			endpoint.jitterStddevVsAvgRTT = 0.0
		}
	}

	// calculate packet loss
	{
		baseSequence := endpoint.sentPackets.sequence - uint16(endpoint.config.SentPacketsBufferSize) + 1 + 0xFFFF
		numSent := 0
		numDropped := 0
		numSamples := endpoint.config.SentPacketsBufferSize / 2
		for i := range numSamples {
			sequence := baseSequence + uint16(i)
			sentPacket := endpoint.sentPackets.find(sequence)
			if sentPacket != nil {
				numSent++
				if !sentPacket.acked {
					numDropped++
				}
			}
		}
		if numSent > 0 {
			packetLoss := float64(numDropped) / float64(numSent) * 100.0
			if math.Abs(endpoint.packetLoss-packetLoss) > 0.00001 {
				endpoint.packetLoss += (packetLoss - endpoint.packetLoss) * endpoint.config.PacketLossSmoothingFactor
			} else {
				endpoint.packetLoss = packetLoss
			}
		} else {
			endpoint.packetLoss = 0.0
		}
	}

	// calculate sent bandwidth
	{
		baseSequence := endpoint.sentPackets.sequence - uint16(endpoint.config.SentPacketsBufferSize) + 1 + 0xFFFF
		var bytesSent int64
		startTime := math.MaxFloat64
		finishTime := 0.0
		numSamples := endpoint.config.SentPacketsBufferSize / 2
		for i := range numSamples {
			sequence := baseSequence + uint16(i)
			sentPacket := endpoint.sentPackets.find(sequence)
			if sentPacket == nil {
				continue
			}
			bytesSent += int64(sentPacket.packetBytes)
			if sentPacket.time < startTime {
				startTime = sentPacket.time
			}
			if sentPacket.time > finishTime {
				finishTime = sentPacket.time
			}
		}
		if startTime != math.MaxFloat64 && finishTime > startTime {
			sentBandwidthKbps := float64(bytesSent) / (finishTime - startTime) * 8.0 / 1000.0
			if math.Abs(endpoint.sentBandwidthKbps-sentBandwidthKbps) > 0.00001 {
				endpoint.sentBandwidthKbps += (sentBandwidthKbps - endpoint.sentBandwidthKbps) * endpoint.config.BandwidthSmoothingFactor
			} else {
				endpoint.sentBandwidthKbps = sentBandwidthKbps
			}
		}
	}

	// calculate received bandwidth
	{
		baseSequence := endpoint.receivedPackets.sequence - uint16(endpoint.config.ReceivedPacketsBufferSize) + 1 + 0xFFFF
		var bytesReceived int64
		startTime := math.MaxFloat64
		finishTime := 0.0
		numSamples := endpoint.config.ReceivedPacketsBufferSize / 2
		for i := range numSamples {
			sequence := baseSequence + uint16(i)
			receivedPacket := endpoint.receivedPackets.find(sequence)
			if receivedPacket == nil {
				continue
			}
			bytesReceived += int64(receivedPacket.packetBytes)
			if receivedPacket.time < startTime {
				startTime = receivedPacket.time
			}
			if receivedPacket.time > finishTime {
				finishTime = receivedPacket.time
			}
		}
		if startTime != math.MaxFloat64 && finishTime > startTime {
			receivedBandwidthKbps := float64(bytesReceived) / (finishTime - startTime) * 8.0 / 1000.0
			if math.Abs(endpoint.receivedBandwidthKbps-receivedBandwidthKbps) > 0.00001 {
				endpoint.receivedBandwidthKbps += (receivedBandwidthKbps - endpoint.receivedBandwidthKbps) * endpoint.config.BandwidthSmoothingFactor
			} else {
				endpoint.receivedBandwidthKbps = receivedBandwidthKbps
			}
		}
	}

	// calculate acked bandwidth
	{
		baseSequence := endpoint.sentPackets.sequence - uint16(endpoint.config.SentPacketsBufferSize) + 1 + 0xFFFF
		var bytesSent int64
		startTime := math.MaxFloat64
		finishTime := 0.0
		numSamples := endpoint.config.SentPacketsBufferSize / 2
		for i := range numSamples {
			sequence := baseSequence + uint16(i)
			sentPacket := endpoint.sentPackets.find(sequence)
			if sentPacket == nil || !sentPacket.acked {
				continue
			}
			bytesSent += int64(sentPacket.packetBytes)
			if sentPacket.time < startTime {
				startTime = sentPacket.time
			}
			if sentPacket.time > finishTime {
				finishTime = sentPacket.time
			}
		}
		if startTime != math.MaxFloat64 && finishTime > startTime {
			ackedBandwidthKbps := float64(bytesSent) / (finishTime - startTime) * 8.0 / 1000.0
			if math.Abs(endpoint.ackedBandwidthKbps-ackedBandwidthKbps) > 0.00001 {
				endpoint.ackedBandwidthKbps += (ackedBandwidthKbps - endpoint.ackedBandwidthKbps) * endpoint.config.BandwidthSmoothingFactor
			} else {
				endpoint.ackedBandwidthKbps = ackedBandwidthKbps
			}
		}
	}
}

// RTT returns the exponentially smoothed moving average round trip time in
// milliseconds.
func (endpoint *Endpoint) RTT() float64 {
	return endpoint.rtt
}

// RTTMin returns the minimum round trip time in milliseconds across the rtt
// history window.
func (endpoint *Endpoint) RTTMin() float64 {
	return endpoint.rttMin
}

// RTTMax returns the maximum round trip time in milliseconds across the rtt
// history window.
func (endpoint *Endpoint) RTTMax() float64 {
	return endpoint.rttMax
}

// RTTAvg returns the average round trip time in milliseconds across the rtt
// history window.
func (endpoint *Endpoint) RTTAvg() float64 {
	return endpoint.rttAvg
}

// JitterAvgVsMinRTT returns the average jitter relative to the minimum rtt in
// milliseconds.
func (endpoint *Endpoint) JitterAvgVsMinRTT() float64 {
	return endpoint.jitterAvgVsMinRTT
}

// JitterMaxVsMinRTT returns the maximum jitter relative to the minimum rtt in
// milliseconds.
func (endpoint *Endpoint) JitterMaxVsMinRTT() float64 {
	return endpoint.jitterMaxVsMinRTT
}

// JitterStddevVsAvgRTT returns the standard deviation of jitter relative to
// the average rtt in milliseconds.
func (endpoint *Endpoint) JitterStddevVsAvgRTT() float64 {
	return endpoint.jitterStddevVsAvgRTT
}

// PacketLoss returns the packet loss as a percentage.
func (endpoint *Endpoint) PacketLoss() float64 {
	return endpoint.packetLoss
}

// Bandwidth returns the sent, received and acked bandwidth in kilobits
// per-second.
//
// Sent bandwidth includes every packet sent in the sample window, whether or
// not it was acked, and counts the assumed network header overhead
// (Config.PacketHeaderSize) in addition to the payload. Received bandwidth
// includes every accepted packet received in the window and counts the assumed
// network header overhead in addition to the received packet bytes, which
// include the reliable packet header. Acked bandwidth includes only sent
// packets in the window that have been acked, using the same byte count as
// sent bandwidth. A figure that cannot be sampled (for example while no
// packets fall in its window) retains its previous value.
func (endpoint *Endpoint) Bandwidth() (sentBandwidthKbps, receivedBandwidthKbps, ackedBandwidthKbps float64) {
	return endpoint.sentBandwidthKbps, endpoint.receivedBandwidthKbps, endpoint.ackedBandwidthKbps
}

// Counters returns the endpoint counters. Index with the Counter* constants.
func (endpoint *Endpoint) Counters() [NumCounters]uint64 {
	return endpoint.counters
}
