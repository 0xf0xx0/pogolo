// stratumclient is simple :3
// we take a conn and a submission channel, provide a template channel to receive [JobTemplate]s over,
// and start mining uwu
//
// the codepath goes
//  1. .Start() starts .readTemplateChanRoutine(),
//     	peeks into the furst byte to determine whether the client is sv1 or sv2,
//     	then calls processSv1Loop() or processSv2Loop() to handle the message loop
//     	it handles the sv2 setup handshake before handing off to processSv2Loop(), per the spec
// 		if the client suggested a difficulty during setup
//      (for sv1, this MUST come before the mining.subscribe to be processed immediately),
//  	pogolo will ensure its above the hard-coded [constants.MIN_DIFFICULTY] and respond with a success.
//     	either way, once setup is done, the message loop func calls
//  2. .startMining(), which sends the furst job to the client and adds the client to the map.
//     	.readTemplateChanRoutine() creates a job with .createJob() and ships it off to the client
// 	   	after calculating the next difficulty adjustment with .calcNextDifficulty() and setDifficulty().
//
// the client submits shares, which are processed into a [commonShare] and handled by
//  3. .validateShareSubmission(), where its processed.
//     	if the share is above the client diff, its hash gets logged into the dupe map
//     	and its difficulty is used to update the hashrate estimation.
//     	if its also above network diff, it gets submitted to the backend with .submitBlock() and hopefully becomes a real block!
//
// the client maintains a [*wire.BlockHeader] and a [*wire.MsgTx]
// 	for the current job header and coinbase txn. this lets the client run independently
// 	and enables greater scaling for larger home swarms. the coinbase txn is created in the main routine
//  with createEmptyCoinbase, and populated by each client in .createJob() with fillCoinbaseTx().
//  the job header obviously comes from the job template, which comes from the backend routine.
//

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.0xf0xx0.eth.limo/0xf0xx0/pogolo/constants"

	"git.0xf0xx0.eth.limo/0xf0xx0/stratum"
	"git.0xf0xx0.eth.limo/0xf0xx0/stratumv2"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/zeebo/xxh3"
)

// all shares are converted into this common struct
type commonShare struct {
	Extranonce2 []byte
	JobID       uint32
	ChannelID   uint32 // only for sv2
	Sequence    uint32 // only for sv2
	Time        uint32
	Version     uint32
	Nonce       uint32
}

// for sv2 batching
type batchShare struct {
	sequence uint32
	diff     float64
}

type blockSubmission struct {
	Header   wire.BlockHeader
	Height   int32
	RawTxns  []byte // pre-serialized non-coinbase transactions
	NumTxns  uint64
	Coinbase *wire.MsgTx
	Share    *commonShare
	ClientID stratum.ID // for lookup in client map
}

// shitty name, but wraps a bufio.reader and net.conn for sv2 handshake
// is dropped afterwards
type wrapperRW struct {
	r io.Reader
	c net.Conn
}

func (t *wrapperRW) Read(b []byte) (int, error) {
	return t.r.Read(b)
}
func (t *wrapperRW) Write(b []byte) (int, error) {
	return t.c.Write(b)
}

// aka gopher
type StratumClient struct {
	CurrentJob          *MiningJob
	PrevJob             *MiningJob // niled when a new block rolls in
	stats               StratumClientStats
	conn                net.Conn
	User                address.Address
	Nickname            string
	UserAgent           string
	TargetDifficulty    float64
	SuggestedDifficulty float64             // overloaded, initially set by client (optional) then used by diff adjust
	ID                  stratum.ID          // used for the extranonce1 (sv1) and channel ID (sv2)
	shareHashes         map[uint64]struct{} // stores hashes for dupe share detection, resets on new job
	shareHashMutex      sync.Mutex
	currentJobMutex     sync.RWMutex
	templateChan        chan *JobTemplate
	submissionChan      chan<- blockSubmission
	protocol            uint8
	extendedChannel     bool
	send, recv          *stratumv2.CipherState
	sendMu              sync.Mutex // serializes sv2 encryption+write; noise nonces must not repeat or reorder
	batchSubmissionChan chan batchShare
	donationPercent     uint8

	logPrefix    string
	errLogPrefix string
}

// handles init and protocol sniffing
func (client *StratumClient) Start(ctx context.Context) {
	defer client.Stop()
	go client.readTemplateChanRoutine()

	/// 5 secs to init
	client.conn.SetReadDeadline(time.Now().Add(time.Second * 5))

	/// sniff to determine protocol
	isSv1, prefix := sniffProtocol(client.conn)
	if len(prefix) == 0 {
		return
	}
	/// ensure we dont lose the sniffed bytes
	reader := io.MultiReader(bytes.NewReader(prefix), client.conn)

	/// delegate to sv1, sv2 handles channel opening
	if isSv1 {
		client.protocol = 1
		client.processSv1Loop(ctx, reader)
	} else {
		/// perform handshake
		pawshake := &stratumv2.HandshakeState{}
		rw := &wrapperRW{
			r: reader,
			c: client.conn,
		}
		/// i could sign a fresh cert here but its way funnier to have a million-year cert
		recv, send, err := pawshake.PerformHandshakeResponder(rw, sv2Cert, sv2StaticKeypair)
		if err != nil {
			client.logErrorf("error during sv2 handshake: %s", err)
			return
		}
		client.send = send
		client.recv = recv

		/// 1. handle SetupConnection

		frame, err := recv.DecryptFrameFromReader(client.conn)
		if err != nil {
			client.logErrorf("error decrypting SetupConnection: %s", err)
			return
		}
		if frame.MessageType != stratumv2.MessageSetupConnection {
			client.logError("furst message not SetupConnection")
			return
		}

		msg := stratumv2.SetupConnection{}
		if err = frame.ToParams(&msg); err != nil {
			client.logErrorf("error decoding SetupConnection: %s", err)
			return
		}

		/// validate message
		if msg.MaxVersion != stratumv2.ProtocolVersion || msg.MinVersion != stratumv2.ProtocolVersion {
			client.writeSv2Msg(&stratumv2.SetupConnectionError{
				ErrorCode: stratumv2.ProtocolVersionMismatchError,
			}, stratumv2.MessageSetupConnectionError)
			client.logError("invalid SV2 version")
			return
		}
		if msg.Protocol != stratumv2.MiningProtocol {
			client.writeSv2Msg(&stratumv2.SetupConnectionError{
				ErrorCode: stratumv2.UnsupportedProtocolError,
			}, stratumv2.MessageSetupConnectionError)
			client.logError("wrong SV2 protocol, not mining")
			return
		}

		/// thou shalt not select thy own work
		if msg.Flags&stratumv2.RequiresWorkSelectionFlag == stratumv2.RequiresWorkSelectionFlag {
			client.writeSv2Msg(&stratumv2.SetupConnectionError{
				Flags:     stratumv2.RequiresWorkSelectionFlag,
				ErrorCode: stratumv2.UnsupportedFeatureFlagsError,
			}, stratumv2.MessageSetupConnectionError)
			client.logError("unsupported feature flags")
			return
		}

		/// check flags
		var requiresStandardChan bool
		if msg.Flags&stratumv2.RequiresStandardJobsFlag == stratumv2.RequiresStandardJobsFlag {
			client.log("standard channel required")
			requiresStandardChan = true
		}

		client.UserAgent = fmt.Sprintf("%s/%s/%s/%s",
			msg.DeviceVendor, msg.DeviceHardwareVersion, msg.DeviceFirmware, msg.DeviceID)

		/* NOTE reasoning: worst-case scenario is Vendor!="" && ID!=""
		 * resulting in "vendor///id"
		 * replace "///", "vendor///id" -> "vendor/id"
		 * replace "//", "/hwver//id" -> "/hwver/id"
		 * then trim "/hwver/id" -> "hwver/id"
		 */
		client.UserAgent = strings.Trim(
			strings.ReplaceAll(
				strings.ReplaceAll(client.UserAgent, "///", "/"),
				"//", "/"),
			"/")

		if client.UserAgent == "" {
			client.UserAgent = "unknown"
		}

		/// write success
		client.writeSv2Msg(&stratumv2.SetupConnectionSuccess{UsedVersion: stratumv2.ProtocolVersion}, stratumv2.MessageSetupConnectionSuccess)

		/// 2. handle channel open
		frame, err = recv.DecryptFrameFromReader(client.conn)
		if err != nil {
			return
		}
		// b, _ = frame.Encode()
		// client.logf("{blue}RX: (%x) %x", frame.MessageType, b)
		switch frame.MessageType {
		case stratumv2.MessageOpenStandardMiningChannel:
			{
				msg := stratumv2.OpenStandardMiningChannel{}
				if err = frame.ToParams(&msg); err != nil {
					client.logErrorf("error decoding OpenStandardMiningChannel: %s", err)
					return
				}

				if !client.validateSv2ChannelOpen(msg.RequestID, msg.MaxTarget, msg.NominalHashRate) {
					return
				}
				if !client.parseIdentity(msg.UserIdentity, msg.RequestID, nil) {
					return
				}

				client.writeSv2Msg(&stratumv2.OpenStandardMiningChannelSuccess{
					RequestID: msg.RequestID,
					ChannelID: uint32(client.ID),
					Target:    msg.MaxTarget,
				}, stratumv2.MessageOpenStandardMiningChannelSuccess)
			}
		case stratumv2.MessageOpenExtendedMiningChannel:
			{
				msg := stratumv2.OpenExtendedMiningChannel{}
				if err = frame.ToParams(&msg); err != nil {
					client.logErrorf("error decoding OpenExtendedMiningChannel: %s", err)
					return
				}

				if requiresStandardChan {
					client.writeSv2Msg(&stratumv2.OpenMiningChannelError{
						RequestID: msg.RequestID,
						ErrorCode: "requires standard channel but requested extended",
					}, stratumv2.MessageOpenMiningChannelError)
					client.logError("requires standard channel but requested extended")
					return
				}
				if msg.MinExtranonceSize > uint16(conf.ExtraNonce2Size) {
					errMsg := fmt.Sprintf("min extranonce size (%d) is greater than configured size (%d)", msg.MinExtranonceSize, conf.ExtraNonce2Size)
					client.writeSv2Msg(&stratumv2.OpenMiningChannelError{
						RequestID: msg.RequestID,
						ErrorCode: errMsg,
					}, stratumv2.MessageOpenMiningChannelError)
					client.logError(errMsg)
					return
				}
				if !client.validateSv2ChannelOpen(msg.RequestID, msg.MaxTarget, msg.NominalHashRate) {
					return
				}
				if !client.parseIdentity(msg.UserIdentity, msg.RequestID, nil) {
					return
				}
				client.extendedChannel = true

				initialTarget := stratumv2.U256{}
				if client.SuggestedDifficulty > 0 {
					initialTarget = diffToTarget(client.SuggestedDifficulty)
				} else {
					initialTarget = diffToTarget(conf.DefaultDifficulty)
				}
				client.writeSv2Msg(&stratumv2.OpenExtendedMiningChannelSuccess{
					OpenStandardMiningChannelSuccess: stratumv2.OpenStandardMiningChannelSuccess{
						RequestID:        msg.RequestID,
						ChannelID:        uint32(client.ID),
						Target:           initialTarget,
						ExtranoncePrefix: client.ID.Bytes(),
					},
					ExtranonceSize: uint16(conf.ExtraNonce2Size),
				}, stratumv2.MessageOpenExtendedMiningChannelSuccess)
			}
		default:
			client.writeSv2Msg(&stratumv2.OpenMiningChannelError{
				RequestID: 0,
				ErrorCode: "second message wasn't a channel open",
			}, stratumv2.MessageOpenMiningChannelError)
			client.logError("second message wasn't a channel open")
			return
		}

		client.protocol = 2
		go client.batchSv2SubmissionsRoutine(ctx)
		client.startMining()
		/// set deadline for furst share
		client.conn.SetReadDeadline(time.Now().Add(time.Minute + time.Second*10*time.Duration(conf.TargetShareInterval)))
		client.processSv2Loop(ctx, client.conn)
	}
}

// kicks off mining
func (client *StratumClient) startMining() {
	globalLog(fmt.Sprintf(
		/// dig, cause gophers, get it?
		"==<<>>=<<>>=<{green}%s{/green} has joined the dig!>=<<>>=<<>>==\n\tid: {green}%s{/green}\n\taddr: {green}%s{/green}\n\tprotocol: {green}sv%d",
		client.Name(), client.ID, client.Addr(), client.protocol,
	))

	if defaultMiningAddr != nil && client.User.EncodeAddress() == defaultMiningAddr.EncodeAddress() {
		client.log("{yellow}mining to pool address")
	}
	/// the client may have suggested a difficulty before fully initialized
	/// if they haven't, we alert them to our default diff here
	if client.SuggestedDifficulty == 0 {
		if client.UserAgent == "cpuminer" || client.UserAgent == "nerdminer" {
			/// use the lowpower diff
			client.setDifficulty(constants.LOWPOWER_DIFFICULTY)
		} else {
			client.setDifficulty(conf.DefaultDifficulty)
		}
	} else {
		if client.protocol == 2 {
			client.logf("guessed initial difficulty {blue}%g", client.SuggestedDifficulty)
		}
	}

	/// i dont think the order matters, but lets send the current template
	/// before adding to the client map, just in case notifyClients gets
	/// called in between (and rapid-fires jobs)
	currTemplateLock.RLock()
	if currTemplate != nil {
		client.TemplateChannel() <- currTemplate
	}
	currTemplateLock.RUnlock()
	clients.Add(client)
	client.stats.startTime = uint64(time.Now().Unix())
}
func (client *StratumClient) Stop() {
	select {
	/// we've already stopped, avoid a panic
	case _, ok := <-client.templateChan:
		if !ok {
			return
		}
	default:
	}

	/// remove ourselves from the client map
	if client.ID != 0 {
		clients.Delete(client.ID)
		globalLog(fmt.Sprintf("==<<>>=<<>>=<{green}%s{/green} has left the dig!>=<<>>=<<>>==", client.Name()))
	}

	client.conn.Close()

	close(client.templateChan)
}

func (client *StratumClient) processSv2Loop(ctx context.Context, reader io.Reader) {
	handledMessages := 0 /// for goroutine yielding under pressure
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		frame, err := client.recv.DecryptFrameFromReader(client.conn)
		switch err {
		case io.ErrClosedPipe, io.EOF:
			return
		case nil:
		default:
			client.logErrorf("failed to decrypt frame: %s", err)
			return
		}

		// b, _ := frame.Encode()
		// client.logf("{blue}RX: (%x) %x", frame.MessageType, b)

		switch frame.MessageType {
		case stratumv2.MessageSubmitSharesExtended:
			{
				if !client.extendedChannel {
					client.logError("extended share submitted on standard channel")
					return
				}
				share := stratumv2.SubmitSharesExtended{}
				if err = frame.ToParams(&share); err != nil {
					client.logErrorf("error decoding SubmitSharesExtended: %s", err)
					return
				}
				if client.CurrentJob == nil {
					client.writeSv2Msg(&stratumv2.SubmitSharesError{
						ChannelID: share.ChannelID,
						ErrorCode: constants.ERROR_NOT_ACCEPTED.Message,
					}, stratumv2.MessageSubmitSharesError)
					client.logError("share before job...?")
					return
				}
				s := &commonShare{
					ChannelID:   share.ChannelID,
					JobID:       share.JobID,
					Time:        share.Time,
					Version:     share.Version,
					Nonce:       share.Nonce,
					Extranonce2: share.Extranonce,
					Sequence:    share.Sequence,
				}
				client.currentJobMutex.RLock()
				client.validateShareSubmission(s, nil)
				client.currentJobMutex.RUnlock()
			}
		case stratumv2.MessageSubmitSharesStandard:
			{
				if client.extendedChannel {
					client.logError("standard share submitted on extended channel")
					return
				}
				share := stratumv2.SubmitSharesStandard{}
				if err = frame.ToParams(&share); err != nil {
					client.logErrorf("error decoding SubmitSharesStandard: %s", err)
					return
				}
				if client.CurrentJob == nil {
					client.writeSv2Msg(&stratumv2.SubmitSharesError{
						ChannelID: share.ChannelID,
						ErrorCode: constants.ERROR_NOT_ACCEPTED.Message,
					}, stratumv2.MessageSubmitSharesError)
					client.logError("share before job...?")
					return
				}
				s := &commonShare{
					ChannelID: share.ChannelID,
					JobID:     share.JobID,
					Time:      share.Time,
					Version:   share.Version,
					Nonce:     share.Nonce,
					Sequence:  share.Sequence,
				}
				client.currentJobMutex.RLock()
				client.validateShareSubmission(s, nil)
				client.currentJobMutex.RUnlock()
			}
		case stratumv2.MessageUpdateChannel:
			{
				msg := stratumv2.UpdateChannel{}
				if err = frame.ToParams(&msg); err != nil {
					client.logErrorf("error decoding UpdateChannel: %s", err)
					return
				}

				if msg.ChannelID != uint32(client.ID) {
					client.writeSv2Msg(&stratumv2.UpdateChannelError{
						ChannelID: msg.ChannelID,
						ErrorCode: constants.ERROR_INV_CHAN_ID.Message,
					}, stratumv2.MessageUpdateChannelError)
					break
				}
				/// if its too large, reject
				/// intentionally loose; if the client wants to UpdateChannel
				/// with the same value thats on them
				if !constants.Target1U256.IsMetBy(msg.MaxTarget) {
					client.logError("new target difficulty too low")
					client.writeSv2Msg(&stratumv2.UpdateChannelError{
						ChannelID: msg.ChannelID,
						ErrorCode: constants.ERROR_LOW_DIFF.Message,
					}, stratumv2.MessageUpdateChannelError)
					break
				}
				/// calc the new difficulty from the new MaxTarget and switch immediately
				/// "When maximum_target is smaller than currently used maximum target
				///  for the channel, upstream node MUST reflect the client’s request
				///  (and send appropriate SetTarget message)."
				client.setDifficulty(calcDifficulty(chainhash.Hash(msg.MaxTarget)))
			}
		case stratumv2.MessageCloseChannel:
			{
				msg := stratumv2.CloseChannel{}
				if err = frame.ToParams(&msg); err != nil {
					client.logErrorf("error decoding CloseChannel: %s", err)
					return
				}
				client.logf("leaving: %s", msg.ReasonCode)
				return
			}
		// ignored
		case stratumv2.MessageSetupConnection:
			{
				client.logError("second SetupConnection requested?")

				client.writeSv2Msg(&stratumv2.SetupConnectionError{
					ErrorCode: constants.ERROR_NOT_ACCEPTED.Message,
				}, stratumv2.MessageSetupConnectionError)
				return
			}
		case stratumv2.MessageOpenStandardMiningChannel:
			{
				msg := stratumv2.OpenStandardMiningChannel{}
				if err = frame.ToParams(&msg); err != nil {
					client.logErrorf("error decoding OpenStandardMiningChannel: %s", err)
					return
				}
				client.logError("second channel requested, unsupported")
				client.writeSv2Msg(&stratumv2.OpenMiningChannelError{
					RequestID: msg.RequestID,
					ErrorCode: constants.ERROR_NOT_ACCEPTED.Message,
				}, stratumv2.MessageOpenMiningChannelError)
				return
			}
		case stratumv2.MessageOpenExtendedMiningChannel:
			{
				msg := stratumv2.OpenExtendedMiningChannel{}
				if err = frame.ToParams(&msg); err != nil {
					client.logErrorf("error decoding OpenExtendedMiningChannel: %s", err)
					return
				}
				client.logError("second channel requested, unsupported")
				client.writeSv2Msg(&stratumv2.OpenMiningChannelError{
					RequestID: msg.RequestID,
					ErrorCode: constants.ERROR_NOT_ACCEPTED.Message,
				}, stratumv2.MessageOpenMiningChannelError)
				return
			}
		default:
			client.logErrorf("unknown method: %x", frame.MessageType)
			return
		}

		/// deadline is a minute + 10x target share interval
		client.conn.SetReadDeadline(time.Now().Add(time.Minute + time.Second*10*time.Duration(conf.TargetShareInterval)))

		/// yield to ensure everyone gets a slot on the cpu
		/// 96 messages appears to be the sweet spot
		if handledMessages++; handledMessages%96 == 0 {
			runtime.Gosched()
			handledMessages = 0
		}
	}
}
func (client *StratumClient) processSv1Loop(ctx context.Context, reader io.Reader) {
	stratumInited := false
	isAuthed := false
	isSubscribed := false
	handledMessages := 0 /// for goroutine yielding under pressure
	scanner := bufio.NewScanner(reader)
	/// reduce scan buffer size, sv1 client messages rarely get close to 128 bytes
	/// this should result in a single 256-byte buffer for each client instead of the default 4096
	/// we also dont need to scan up to 65535 bytes, 512 gives plenty of headroom
	scanBuf := make([]byte, 0, 256)
	scanner.Buffer(scanBuf, 512)

	/// processing loop
	/// this should be async but
	/// 1) it complicates shutdown and
	/// 2) theres no point imo, everything gets handled in order anyway
	/// its fast enough
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return
		default:
		}

		/// messages are newline separated (either lf or crlf)
		line := scanner.Bytes()

		/// process the message
		m, err := decodeStratumMessage(line)
		if err != nil {
			client.logErrorf("stratum decode error: %s", err)
			return
		}
		// client.logErrorf("%+v", m)

		switch m.GetMethod() {
		case stratum.MethodMiningSubmit:
			{
				if !stratumInited {
					client.logError("submit before subscribe")
					client.writeSv1Msg(m.RespondError(constants.ERROR_NOT_SUBBED))
					return
				}
				share := stratum.Share{}
				if err := share.FromRequest(m); err != nil {
					client.logErrorf("error processing %s: %s", m.Method, err)
					client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
					return
				}
				jobID, _ := strconv.ParseUint(share.JobID, 16, 64)

				client.currentJobMutex.RLock()
				if client.CurrentJob == nil {
					client.currentJobMutex.RUnlock()
					client.writeSv1Msg(m.RespondError(constants.ERROR_NOT_ACCEPTED))
					client.logError("share before job...?")
					return
				}
				s := &commonShare{
					JobID:       uint32(jobID),
					Time:        share.Time,
					Version:     uint32(client.CurrentJob.Version),
					Nonce:       share.Nonce,
					Extranonce2: share.Extranonce2,
				}
				if client.PrevJob != nil && jobID == client.PrevJob.ID {
					s.Version = uint32(client.PrevJob.Version)
				}
				/// BIP-310
				// we *could* reject here, but i want to keep validation centralized
				if share.VersionMask > -1 {
					s.Version = (s.Version & ^constants.VERSION_ROLLING_MASK) | (uint32(share.VersionMask) & constants.VERSION_ROLLING_MASK)
				}
				client.validateShareSubmission(s, m)
				client.currentJobMutex.RUnlock()
			}
		case stratum.MethodMiningConfigure:
			{
				params := stratum.MiningConfigureParams{}
				if err := params.FromRequest(m); err != nil {
					client.logErrorf("error processing %s: %s", m.Method, err)
					client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
					return
				}
				res := stratum.MiningConfigureResult{}
				if params.Supports(stratum.ExtensionVersionRolling) {
					rollingConfig, err := params.GetVersionRolling()
					if err != nil {
						client.logErrorf("couldnt parse version rolling config: %s", err)
						client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
						return
					}
					/// bip-310
					/// do we even care about the calced mask? its within our constant,
					// and if the client rolls outside its provided range thats a client issue
					// just tell the client its computed mask
					clientMask := constants.VERSION_ROLLING_MASK & uint32(rollingConfig.Mask)
					err = res.SetVersionRolling(stratum.VersionRollingConfigurationResult{Accepted: true, Mask: clientMask})
					if err != nil {
						/// uhhhhhhhhhhhhhhhh
						/// honestly just leave this as a panic
						panic(err)
					}
				}

				client.writeSv1Msg(res.ToResponse(m.MessageID))
			}
		case stratum.MethodMiningAuthorize:
			{
				if isAuthed {
					return
				}
				params := stratum.MiningAuthorizeParams{}
				if err := params.FromRequest(m); err != nil {
					client.logErrorf("error processing %s: %s", m.Method, err)
					client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
					return
				}
				if conf.Sv1Password != "" && params.Password != conf.Sv1Password {
					client.logError("invalid password")
					client.writeSv1Msg(m.RespondError(constants.ERROR_UNAUTHORIZED))
					return
				}

				if !client.parseIdentity(params.Username, 0, m) {
					client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
					return
				}

				client.writeSv1Msg(stratum.NewBooleanResponse(m.MessageID, true))
				isAuthed = true
			}
		case stratum.MethodMiningSubscribe:
			{
				if isSubscribed {
					return
				}
				params := stratum.MiningSubscribeParams{}
				if err := params.FromRequest(m); err != nil {
					client.logErrorf("error processing %s: %s", m.Method, err)
					client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
					return
				}
				client.UserAgent = parseUserAgent(params.UserAgent)
				if client.UserAgent == "luckyminer" {
					/// unsupported
					client.writeSv1Msg(m.RespondError(constants.ERROR_NOT_ACCEPTED))
					return
				}
				if params.Extranonce1 != nil {
					if _, ok := clients.Get(*params.Extranonce1); ok {
						client.logError("requested extranonce is in use")
						client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
						return
					}
					client.ID = *params.Extranonce1
					client.logf("got extranonce %s", client.ID)
				}
				responseParams := stratum.MiningSubscribeResult{
					Subscriptions: []stratum.MiningSubscription{
						{
							Method:    stratum.MethodMiningNotify,
							SessionID: client.ID,
						},
					},
					Extranonce1:     client.ID,
					Extranonce2Size: uint32(conf.ExtraNonce2Size),
				}
				client.writeSv1Msg(responseParams.ToResponse(m.MessageID))
				isSubscribed = true
			}
		case stratum.MethodMiningSuggestDifficulty:
			{
				/// only accept a suggested difficulty if we haven't got one before
				if conf.IgnoreSuggDiff || client.SuggestedDifficulty > 0 {
					client.writeSv1Msg(m.RespondError(constants.ERROR_NOT_ACCEPTED))
					break
				}

				params := stratum.MiningSuggestDifficultyParams{}
				if err := params.FromRequest(m); err != nil {
					client.logErrorf("error processing %s: %s", m.Method, err)
					client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
					return
				}
				suggestedDiff := math.Abs(params.Difficulty)
				if suggestedDiff >= constants.MIN_DIFFICULTY {
					/// this comment is just for visual spacing
					client.SuggestedDifficulty = suggestedDiff
					client.writeSv1Msg(stratum.NewBooleanResponse(m.MessageID, true))
					client.logf("accepted suggested difficulty {blue}%g", suggestedDiff)
				} else {
					client.writeSv1Msg(m.RespondError(constants.ERROR_NOT_ACCEPTED))
					client.logError("rejected suggested difficulty")
				}
			}
		case stratum.MethodMiningExtranonceSubscribe:
			{
				/// we dont care
				client.writeSv1Msg(stratum.NewBooleanResponse(m.MessageID, true))
			}
		default:
			{
				client.writeSv1Msg(m.RespondError(constants.ERROR_UNK_METHOD))
				client.logErrorf("unknown stratum message: %+v", m)
			}
		}

		/// we only send work after authed and subbed (and set a flag so we dont do this again)
		if isAuthed && isSubscribed && !stratumInited {
			stratumInited = true

			client.startMining()
		}

		/// deadline is a minute + 10x target share interval
		client.conn.SetReadDeadline(time.Now().Add(time.Minute + time.Second*10*time.Duration(conf.TargetShareInterval)))
		/// 96 messages appears to be the sweet spot
		if handledMessages++; handledMessages%96 == 0 {
			runtime.Gosched()
			handledMessages = 0
		}
	}

	if err := scanner.Err(); err != nil {
		var ne *net.OpError
		switch {
		case errors.Is(err, io.ErrClosedPipe), errors.Is(err, io.EOF):
		case errors.As(err, &ne):
			client.logErrorf("%s", ne.Err)
		default:
			client.logErrorf("read error: %s", err)
		}
		return
	}
}

// aims for the .TargetShareInterval
// we likely need a different algo for diffs <=16, if it becomes an issue
func (client *StratumClient) calcNextDifficulty() {
	if client.stats.avgSubmissionDelta == 0 {
		return
	}
	/// negative = running slow, positive = running fast
	/// round it to avoid floating point madness
	difference := math.Round(float64(conf.TargetShareInterval) - client.stats.avgSubmissionDelta/1000)
	absDifference := math.Abs(difference)
	/// natural variance is +- 1-3s, this adjustment routine seems to consistently
	/// tighten it to +-1s
	if absDifference < 1 {
		return
	}
	delta := 0.0
	/// for diffs below 512, use low-power routine
	if client.TargetDifficulty <= 512.0 {
		delta = client.TargetDifficulty * (1 + (absDifference * 0.1))
	} else {
		/// cap the adjustment at +-1024
		delta = min(math.Pow(2, absDifference*2), 1024)
	}
	if difference < 0 {
		delta = -(delta / 2) /// we want to be more conservative when adjusting downwards
	}

	client.SuggestedDifficulty = max(client.TargetDifficulty+delta, constants.MIN_DIFFICULTY)
	client.logf("queued diff adjustment by {blue}%+g{/blue} to {blue}%g", delta, client.SuggestedDifficulty)
}
func (client *StratumClient) setDifficulty(newDiff float64) error {
	if newDiff <= 0 || newDiff == client.TargetDifficulty {
		return nil
	}
	if client.protocol == 1 {
		setdiff := &stratum.MiningSetDifficultyParams{
			Difficulty: newDiff,
		}
		if err := client.writeSv1Msg(setdiff.ToNotification()); err != nil {
			return err
		}
	} else {
		target := diffToTarget(newDiff)
		msg := &stratumv2.SetTarget{
			ChannelID: uint32(client.ID),
			MaxTarget: target,
		}
		if err := client.writeSv2Msg(msg, stratumv2.MessageSetTarget); err != nil {
			return err
		}
	}
	client.TargetDifficulty = newDiff
	client.logf("adjusting share target to {blue}%g", newDiff)
	return nil
}

func (client *StratumClient) TemplateChannel() chan<- *JobTemplate {
	return client.templateChan
}
func (client *StratumClient) readTemplateChanRoutine() {
	for {
		template, ok := <-client.templateChan
		if !ok {
			/// closed
			return
		}

		newJob := client.createJob(template)

		/// vardiff
		if !conf.DisableVarDiff {
			client.calcNextDifficulty()
		}

		if client.protocol == 1 {
			merkleBranches := make([][]byte, len(template.MerkleBranch))
			for i, branch := range template.MerkleBranch {
				merkleBranches[i] = branch[:]
			}
			params := &stratum.MiningNotifyParams{
				JobID:          strconv.FormatUint(template.ID, 16),
				PrevBlockHash:  newJob.PrevBlock,
				MerkleBranches: merkleBranches,
				Version:        uint32(newJob.Version),
				Bits:           template.Bits[:],
				Timestamp:      newJob.Header.Timestamp,
				CoinbasePart1:  newJob.CoinbaseBytes[:newJob.CoinbaseExtranonce2Idx-int(constants.EXTRANONCE_SIZE)],
				CoinbasePart2:  newJob.CoinbaseBytes[newJob.CoinbaseExtranonce2Idx+int(conf.ExtraNonce2Size):],
				Clean:          true,
			}

			/// send diff before sending job in SV1; diff changes apply to the next job
			if err := client.setDifficulty(client.SuggestedDifficulty); err != nil {
				if errors.Is(err, net.ErrClosed) {
					/// client died and we didnt notice?
					client.Stop()
					return
				}
				client.logErrorf("error adjusting difficulty: %s", err)
			}
			err := client.writeSv1Msg(params.ToNotification())
			if err != nil {
				client.logErrorf("error sending job: %s", err)
			}
		} else {
			prevhash := &stratumv2.SetNewPrevHash{
				ChannelID: uint32(client.ID),
				JobID:     uint32(template.ID),
				PrevHash:  stratumv2.U256(*newJob.PrevBlock),
				MinTime:   uint32(newJob.Header.Timestamp.Unix()), /// should be equiv to Clean=true
				Bits:      newJob.Header.Bits,
			}
			if client.extendedChannel {
				merklePath := make([]stratumv2.U256, len(template.MerkleBranch))
				for i, h := range template.MerkleBranch {
					merklePath[i] = stratumv2.U256(*h)
				}
				job := &stratumv2.NewExtendedMiningJob{
					ChannelID:             uint32(client.ID),
					JobID:                 uint32(template.ID),
					MinTime:               []uint32{ /* empty,provided by setprevhash */ },
					Version:               uint32(newJob.Version),
					MerklePath:            merklePath,
					VersionRollingAllowed: true,
					CoinbasePrefix:        newJob.CoinbaseBytes[:newJob.CoinbaseExtranonce2Idx-int(constants.EXTRANONCE_SIZE)],
					CoinbaseSuffix:        newJob.CoinbaseBytes[newJob.CoinbaseExtranonce2Idx+int(conf.ExtraNonce2Size):],
				}
				if err := client.writeSv2Msg(job, stratumv2.MessageNewExtendedMiningJob); err != nil {
					client.logError(err.Error())
				}
			} else {
				job := &stratumv2.NewMiningJob{
					ChannelID:  uint32(client.ID),
					JobID:      uint32(template.ID),
					MinTime:    []uint32{ /* provided by setprevhash */ },
					Version:    uint32(newJob.Version),
					MerkleRoot: stratumv2.U256(newJob.Header.MerkleRoot),
				}
				if err := client.writeSv2Msg(job, stratumv2.MessageNewMiningJob); err != nil {
					client.logError(err.Error())
				}
			}
			if err := client.writeSv2Msg(prevhash, stratumv2.MessageSetNewPrevHash); err != nil {
				client.logError(err.Error())
			}
			/// SV2 diff changes must be sent AFTER the new job,
			/// according to https://github.com/stratum-mining/interoperability-tests-sv2
			if err := client.setDifficulty(client.SuggestedDifficulty); err != nil {
				if errors.Is(err, net.ErrClosed) {
					/// client died and we didnt notice?
					client.Stop()
					return
				}
				client.logErrorf("error adjusting difficulty: %s", err)
			}
		}

		/// reset dupe share map
		/// yes, with storing the previous job this does nuke dupe detection for that
		/// idc, if you wanna waste bandwidth and/or hashrate thats a you problem
		/// dumbfuck
		client.shareHashMutex.Lock()
		for h := range client.shareHashes {
			delete(client.shareHashes, h)
		}
		client.shareHashMutex.Unlock()

		/// update job after everything to give the new job some time to be sent and switched to
		/// (reduces the chance of shares being submitted mid-job change)
		client.currentJobMutex.Lock()
		/// new prevhash, discard all work
		if client.CurrentJob != nil {
			client.PrevJob = client.CurrentJob
			if !newJob.PrevBlock.IsEqual(client.CurrentJob.PrevBlock) {
				client.PrevJob = nil
			}
		}
		client.CurrentJob = &newJob
		client.currentJobMutex.Unlock()
	}
}
func (client *StratumClient) createJob(template *JobTemplate) MiningJob {
	blockHeader := wire.BlockHeader{
		Version:    template.Header.Version,
		PrevBlock:  template.Header.PrevBlock,
		MerkleRoot: template.Header.MerkleRoot,
		Timestamp:  template.Header.Timestamp,
		Bits:       template.Header.Bits,
		Nonce:      template.Header.Nonce,
	}

	/// copy the coinbase, we don't wanna share it now x3
	coinbaseTx := addCoinbasePayout(client.ID, client.User, template.CoinbaseTx.Copy(), template.Subsidy)

	/// serialized without the witness, we handle that on submission
	serializedCoinbaseTx := serializeCoinbaseTx(coinbaseTx)

	/// split coinbase for clients
	inputScript := coinbaseTx.TxIn[0].SignatureScript

	/// find the split point, right after the input
	partOneIndex := bytes.Index(serializedCoinbaseTx, inputScript)
	if partOneIndex < 0 {
		panic("partOneIndex shoudnt be below 0")
	}
	partOneIndex += len(inputScript)

	/// preallocate the merkle scratch used by UpdateHeader
	/// slot 0 points to a per-job buffer so share validation is alloc-free
	merkleScratch := make([]*chainhash.Hash, len(template.MerkleBranch)+1)
	merkleScratch[0] = &chainhash.Hash{}
	copy(merkleScratch[1:], template.MerkleBranch)

	/// mainly for standard chans, compute initial merkle
	/// en2 rolling forces a recompute, see [MiningJob.UpdateHeader]
	*merkleScratch[0] = simdSha256d(serializedCoinbaseTx)
	blockHeader.MerkleRoot = merkleRootFromBranches(merkleScratch)

	return MiningJob{
		ID:                     template.ID,
		Header:                 blockHeader,
		Height:                 int32(template.Height),
		CoinbaseTx:             *coinbaseTx,
		CoinbaseBytes:          serializedCoinbaseTx,
		CoinbaseExtranonce2Idx: partOneIndex - int(conf.ExtraNonce2Size),
		Version:                blockHeader.Version,
		MerkleBranch:           template.MerkleBranch,
		merkleScratch:          merkleScratch,
		MinTime:                template.MinTime,
		MaxTime:                template.MaxTime,
		NetworkDiff:            template.NetworkDiff,
		PrevBlock:              &blockHeader.PrevBlock,
		RawTxns:                template.RawTxns,
		NumTxns:                template.NumTxns,
		Bits:                   template.Bits,
	}
}

// returns the nickname if set and falls back to the id
func (client *StratumClient) Name() string {
	if client.Nickname != "" {
		return client.Nickname
	}
	return client.ID.String()
}
func (client *StratumClient) Addr() net.Addr {
	return client.conn.RemoteAddr()
}

// parses `addr[.workername]` into client.User and client.Nickname
func (client *StratumClient) parseIdentity(userIdentity string, requestID uint32, msg *stratum.Request) (ok bool) {
	addr, nick, err := parseUserIdentity(userIdentity)
	if err != nil {
		client.logErrorf("failed decoding address: %s", err)
		if msg != nil {
			client.writeSv1Msg(msg.RespondError(constants.ERROR_UNPROCESSABLE))
		} else {
			client.writeSv2Msg(&stratumv2.OpenMiningChannelError{
				RequestID: requestID,
				ErrorCode: stratumv2.UnknownUserError,
			}, stratumv2.MessageOpenMiningChannelError)
		}
		return false
	}
	client.User = addr
	client.Nickname = nick

	/// recreate log prefixes
	client.createLogPrefixes()
	return true
}

// ["name"] prefixes to log lines
func (client *StratumClient) createLogPrefixes() {
	nameLen := len(client.Name())
	sb := strings.Builder{}
	sb.Grow(17 + nameLen)
	sb.WriteString("[{green}")
	sb.WriteString(client.Name())
	sb.WriteString("{/green}] ")
	client.logPrefix = sb.String()

	sb.Reset()
	sb.Grow(29 + nameLen)
	sb.WriteString("{cyan}[{/cyan}")
	sb.WriteString(client.Name())
	sb.WriteString("{cyan}]{/cyan} ")
	client.errLogPrefix = sb.String()
}
func (client *StratumClient) validateSv2ChannelOpen(requestID uint32, maxTarget stratumv2.U256, nominalHashRate float32) bool {
	// validate max target
	if constants.Target1U256.Compare(maxTarget) == 1 {
		client.logError("provided max target is out of range")
		client.logErrorf("{red}%s{/red} > {green}%s", maxTarget.String(), constants.Target1U256.String())
		client.writeSv2Msg(&stratumv2.OpenMiningChannelError{
			RequestID: requestID,
			ErrorCode: stratumv2.MaxTargetOutOfRangeError,
		}, stratumv2.MessageOpenMiningChannelError)
		return false
	}

	// guesstimate target difficulty from hashrate
	if nominalHashRate > 0 {
		cast := float64(nominalHashRate)
		client.SuggestedDifficulty = calcDiffFromHashrate(cast)
		client.stats.hashrate = cast
	}
	return true
}
func (client *StratumClient) validateShareSubmission(share *commonShare, m *stratum.Request) {
	/// externally locked
	job := client.CurrentJob
	if share.JobID != uint32(client.CurrentJob.ID) &&
		(client.PrevJob == nil || share.JobID != uint32(client.PrevJob.ID)) {
		client.stats.sharesRejected++
		if m != nil {
			client.writeSv1Msg(m.RespondError(constants.ERROR_STALE))
		} else {
			client.writeSv2Msg(&stratumv2.SubmitSharesError{
				ChannelID:      uint32(client.ID),
				SequenceNumber: share.Sequence,
				ErrorCode:      stratumv2.StaleShareError,
			}, stratumv2.MessageSubmitSharesError)
		}
		client.logError("share rejected: stale job")
		return
	}
	if client.PrevJob != nil && share.JobID == uint32(client.PrevJob.ID) {
		client.logError("{yellow}submission for previous job")
		job = client.PrevJob
	}

	if share.ChannelID != 0 && share.ChannelID != uint32(client.ID) {
		client.stats.sharesRejected++
		client.writeSv2Msg(&stratumv2.SubmitSharesError{
			ChannelID:      uint32(client.ID),
			SequenceNumber: share.Sequence,
			ErrorCode:      stratumv2.InvalidChannelIDError,
		}, stratumv2.MessageSubmitSharesError)
		client.logError("share rejected: invalid channel ID")
		return
	}

	/// recover the mask from the final version for validation
	shareMask := (^uint32(job.Version) & share.Version) | (share.Version & constants.VERSION_ROLLING_MASK)
	/// NAND the share mask with the version mask to validate
	masked := (shareMask & ^constants.VERSION_ROLLING_MASK)
	if masked != 0 {
		println(job.Version, share.Version, masked)
		client.stats.sharesRejected++
		if client.protocol == 1 {
			client.writeSv1Msg(m.RespondError(constants.ERROR_INV_VER_MASK))
		} else {
			client.writeSv2Msg(&stratumv2.SubmitSharesError{
				ChannelID:      uint32(client.ID),
				SequenceNumber: share.Sequence,
				ErrorCode:      stratumv2.Error(constants.ERROR_INV_VER_MASK.Message),
			}, stratumv2.MessageSubmitSharesError)
		}
		client.logError("share rejected: invalid version mask")
		return
	}

	ntime := int64(share.Time)
	if (job.MinTime > 0 && ntime < job.MinTime) || (job.MaxTime > 0 && ntime > job.MaxTime) {
		if client.protocol == 1 {
			client.writeSv1Msg(m.RespondError(constants.ERROR_BAD_TIME))
		} else {
			client.writeSv2Msg(&stratumv2.SubmitSharesError{
				ChannelID:      uint32(client.ID),
				SequenceNumber: share.Sequence,
				ErrorCode:      stratumv2.Error(constants.ERROR_BAD_TIME.Message),
			}, stratumv2.MessageSubmitSharesError)
		}
		client.stats.sharesRejected++
		client.logError("share rejected: invalid timestamp")
		return
	}
	/// verify the difficulty
	/// the backing node will do the full block validation, we only care if the
	/// submission was high enough
	updatedHeader, ok := job.UpdateHeader(client.ID, share)
	if !ok {
		if client.protocol == 1 {
			client.writeSv1Msg(m.RespondError(constants.ERROR_UNPROCESSABLE))
		} else {
			client.writeSv2Msg(&stratumv2.SubmitSharesError{
				ChannelID:      uint32(client.ID),
				SequenceNumber: share.Sequence,
				ErrorCode:      stratumv2.Error(constants.ERROR_UNPROCESSABLE.Message),
			}, stratumv2.MessageSubmitSharesError)
		}
		client.logError("invalid extranonce2 length")
		return
	}

	shareHash := simdHeaderHash(updatedHeader)
	shareHashXXH3 := xxh3.Hash(shareHash[:])
	shareDiff := calcDifficulty(shareHash)

	if shareDiff < client.TargetDifficulty {
		if client.protocol == 1 {
			client.writeSv1Msg(m.RespondError(constants.ERROR_LOW_DIFF))
		} else {
			client.writeSv2Msg(&stratumv2.SubmitSharesError{
				ChannelID:      uint32(client.ID),
				SequenceNumber: share.Sequence,
				ErrorCode:      stratumv2.DifficultyTooLowError,
			}, stratumv2.MessageSubmitSharesError)
		}
		client.stats.sharesRejected++
		l := diffTooLowLog{
			shareDiff:  shareDiff,
			targetDiff: client.TargetDifficulty,
		}
		client.logError(l.String())
		return
	}

	client.shareHashMutex.Lock()
	/// check if share is dupe
	if _, ok := client.shareHashes[shareHashXXH3]; ok {
		if m != nil {
			client.writeSv1Msg(m.RespondError(constants.ERROR_DUPE_SHARE))
		} else {
			client.writeSv2Msg(&stratumv2.SubmitSharesError{
				ChannelID:      uint32(client.ID),
				SequenceNumber: share.Sequence,
				ErrorCode:      stratumv2.Error(constants.ERROR_DUPE_SHARE.Message),
			}, stratumv2.MessageSubmitSharesError)
		}
		client.stats.sharesRejected++
		client.logError("share rejected: duplicate")
		return
	}
	/// add to dupe map
	client.shareHashes[shareHashXXH3] = struct{}{}
	client.shareHashMutex.Unlock()

	if shareDiff >= job.NetworkDiff && !conf.Benchmarking {
		/// !!! block! dont say ANYTHING until after submitted
		/// copy header and coinbase to avoid overwrites
		submission := blockSubmission{
			ClientID: client.ID,
			Header: wire.BlockHeader{
				Version:    updatedHeader.Version,
				PrevBlock:  updatedHeader.PrevBlock,
				MerkleRoot: updatedHeader.MerkleRoot,
				Timestamp:  updatedHeader.Timestamp,
				Bits:       updatedHeader.Bits,
				Nonce:      updatedHeader.Nonce,
			},
			Height:   job.Height,
			RawTxns:  job.RawTxns,
			NumTxns:  job.NumTxns,
			Coinbase: job.CoinbaseTx.Copy(),
			Share:    share,
		}

		client.submissionChan <- submission
		client.log("{yellow}block candidate submitted")
	}

	if client.protocol == 1 {
		client.writeSv1Msg(stratum.NewBooleanResponse(m.MessageID, true))
	} else {
		/// not gonna bother batching logs, just share acks
		client.batchSubmissionChan <- batchShare{sequence: share.Sequence, diff: client.TargetDifficulty}
	}

	/// vanity things
	if shareDiff > client.stats.bestDiff {
		client.stats.bestDiff = shareDiff
		client.log("{green}new best session diff!")
	}
	client.stats.sharesAccepted++
	/// update with the target diff for a more accurate estimation
	client.stats.update(client.TargetDifficulty)
	l := shareAcceptLog{
		shareDiff:  shareDiff,
		targetDiff: client.TargetDifficulty,
		bestDiff:   client.stats.bestDiff,
		shareHash:  shareHash.String(),
		version:    updatedHeader.Version,
		nonce:      share.Nonce,
		id:         client.ID,
		en2:        share.Extranonce2,
		hashrate:   client.stats.HashrateMH(),
		delta:      client.stats.avgSubmissionDelta / 1000,
	}
	client.log(l.String())
}

// batch sv2 submissions into windows, each share bumping the window by a bit
func (client *StratumClient) batchSv2SubmissionsRoutine(ctx context.Context) {
	maxWindow := time.Second * time.Duration(conf.ShareBatchWindowSize)
	remainingWindow := maxWindow
	lastSequence := uint32(0)
	batchSize := uint32(0)
	diffSum := float64(0)
	timer := time.NewTimer(remainingWindow)
	defer timer.Stop()

	for {
		startTime := time.Now()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if batchSize > 0 {
				client.writeSv2Msg(&stratumv2.SubmitSharesSuccess{
					ChannelID:               uint32(client.ID),
					LastSequenceNumber:      lastSequence,
					NewSubmitsAcceptedCount: batchSize,
					NewSharesSum:            uint64(diffSum),
				}, stratumv2.MessageSubmitSharesSuccess)
				diffSum = 0
				batchSize = 0
				remainingWindow = maxWindow
				timer.Reset(remainingWindow)
			}
		case seq := <-client.batchSubmissionChan:
			lastSequence = seq.sequence
			diffSum += seq.diff
			batchSize++

			/// just in case
			if batchSize >= 65500 {
				remainingWindow = 0
				continue
			}

			elapsed := time.Since(startTime)
			if elapsed >= remainingWindow {
				remainingWindow = 0
				continue
			}

			bump := maxWindow * time.Second / (elapsed + time.Second)
			remainingWindow = max(0, min(remainingWindow-elapsed+bump, maxWindow))
			timer.Reset(remainingWindow)
		}
	}
}

// chatter
func (client *StratumClient) writeSv1Msg(msg stratum.Message) error {
	b, err := msg.Marshal()
	if err != nil {
		client.logErrorf("failed to marshal message: %s", err)
		return err
	}

	// client.logErrorf("%s", b)

	return client.writeConn(b)
}
func (client *StratumClient) writeSv2Msg(payload stratumv2.Codable, messageType stratumv2.MessageType) error {
	frame, err := stratumv2.NewFrame(messageType, stratumv2.ExtensionTypeCore, payload)
	if err != nil {
		client.logErrorf("failed to encode payload: %s", err)
		return err
	}

	/// encrypt and write atomically: concurrent writers could otherwise reuse
	/// a nonce or interleave frames, both of which break decryption
	client.sendMu.Lock()
	defer client.sendMu.Unlock()
	enc, err := client.send.EncryptFrame(frame)
	if err != nil {
		client.logErrorf("failed to encrypt frame: %s", err)
		return err
	}
	return client.writeConn(enc)
}
func (client *StratumClient) writeConn(b []byte) error {
	/// if it takes 3 seconds to write somethings fucked
	client.conn.SetWriteDeadline(time.Now().Add(time.Second * 3))
	_, err := client.conn.Write(b)
	return err
}

// logging
func (client *StratumClient) logf(s string, a ...any) {
	client.log(fmt.Sprintf(s, a...))
}
func (client *StratumClient) log(s string) {
	sb := strings.Builder{}
	sb.Grow(len(s) + 32)
	sb.WriteString(client.logPrefix)
	sb.WriteString(s)
	globalLog(sb.String())
}
func (client *StratumClient) logErrorf(s string, a ...any) {
	client.logError(fmt.Sprintf(s, a...))
}
func (client *StratumClient) logError(s string) {
	sb := strings.Builder{}
	sb.Grow(len(s) + 32)
	sb.WriteString(client.errLogPrefix)
	sb.WriteString(s)
	globalLogError(sb.String())
}

// clients are given an id, a job, and a channel to submit blocks on
func createClient(conn net.Conn, submissionChannel chan<- blockSubmission) *StratumClient {
	client := &StratumClient{
		ID:                  clientIDHash(conn.LocalAddr().String(), conn.RemoteAddr().String()),
		stats:               StratumClientStats{},
		conn:                conn,
		templateChan:        make(chan *JobTemplate, 1),
		submissionChan:      submissionChannel,
		batchSubmissionChan: make(chan batchShare, 5),
		// allocate enough space to store the expected number of share hashes before a new job is sent out
		// 15 is a good starter, default config results in 12 shares per job and the map will grow as needed
		shareHashes: make(map[uint64]struct{}, 15),
	}
	client.createLogPrefixes()
	return client
}
