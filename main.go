/*
	/pogolo - decentralize or die/

solo db-less bitcoin-only mining pool, meant for lan swarms, not the internet;
start it, point your miners to it, and watch the logs roll by

think of this as public-pool but minimal and for self-sovereign nerds

infinite thanks to [github.com/btcsuite/btcd] for bitcoin tooling and public-pool for reference

setup:

	mkdir $XDG_CONFIG_HOME/pogolo
	pogolo --writedefaultconf $XDG_CONFIG_HOME/pogolo/pogolo.toml # or copy pogolo.example.toml to `$XDG_CONFIG_HOME/pogolo/pogolo.toml`
	# then configure the interface, backend, and auth

usage:

	pogolo [options]

options:

	--conf path, --config path, -c path     config file path (default: "$XDG_CONFIG_HOME/pogolo/pogolo.toml")
	--writedefaultconf path                 write default config to path and exit
	--generate-authority-key, --genauthkey  generate a static SV2 authority key
	--prof dir, --profile dir               write cpu and memory profiles to dir
	--logfile file                          write logs to file
	--license                               print the GNU AGPL license
	--help, -h                              show help
	--version, -v                           print the version
	--color                                 force enable color output
	--nocolor                               force disable color output

environment overrides:

	POGOLO_HOST: # overrides [pogolo].host
	POGOLO_BACKEND_HOST: # overrides [backend].host
	POGOLO_BACKEND_RPCAUTH: # overrides [backend].rpcauth
*/
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"capnproto.org/go/capnp/v3/exc"
	"git.0xf0xx0.eth.limo/0xf0xx0/pogolo/constants"
	"git.0xf0xx0.eth.limo/0xf0xx0/pogolo/ipc"
	"git.0xf0xx0.eth.limo/0xf0xx0/stratumv2"

	"git.0xf0xx0.eth.limo/0xf0xx0/oigiki"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/pelletier/go-toml/v2"
	"github.com/urfave/cli/v3"
)

// name and version
const (
	NAME    = "pogolo"
	VERSION = "1.8.0"
)

var (
	COMMIT = ""
	DIRTY  = ""
)

var _ = func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				COMMIT = setting.Value[:7]
			}
			if setting.Key == "vcs.modified" {
				if setting.Value == "true" {
					DIRTY = "-dirty"
				}
			}
		}
	}

	return ""
}()

const commandHelpTemplate = `Usage:
   {green}{{.Name}} {blue}[options]{/}

Options:{blue}
   {{range .VisibleFlags}}{{.String}}
   {{end}}{/}
Version:
   {green}v{{.Version}}{/green}

Home page:
   {green}{underline}https://git.0xf0xx0.eth.limo/0xf0xx0/{{.Name}}{/}

Copyright (C) 2026  {bg#262638}{#f04651}Hex{#deaf8e}fox{/}

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU Affero General Public License for more details.

A copy of the GNU Affero General Public License is
embedded within this program. It can be acquired via {green}{{.Name}} {blue}--license{/} and
the API endpoint {green}/license.txt{/green}.
Otherwise, see {green}{underline}https://www.gnu.org/licenses/{/}.
`

// global state
var (
	/// config stuffs
	conf               Config
	backend            *rpcclient.Client
	ipcBackend         *ipc.IpcClient
	backendChainParams *chaincfg.Params /// used for address decoding and coinbase creation
	defaultMiningAddr  address.Address
	logFile            *os.File

	/// runtime state
	clients          = &clientMap{} // map of active client ids to clients
	currTemplate     *JobTemplate
	currTemplateID   uint64
	currTemplateLock sync.RWMutex
	triggerGBT       = make(chan struct{}, 1)    /// global cause it gets passed around :\
	foundBlocks      = make([]solvedBlock, 0, 5) /// not gonna bother mutexing this unless it becomes an issue
	serverStartTime  time.Time

	/// sv2
	sv2Cert             *stratumv2.SIGNATURE_NOISE_MESSAGE
	sv2AuthorityKeypair *stratumv2.Keypair
	sv2StaticKeypair    *stratumv2.Keypair
)

func requestGBT() {
	select {
	case triggerGBT <- struct{}{}:
	default:
	}
}

func main() {
	cli.RootCommandHelpTemplate = oigiki.ProcessTags(commandHelpTemplate)
	app := &cli.Command{
		Name:                   NAME,
		Version:                fmt.Sprintf("%s-%s%s", VERSION, COMMIT, DIRTY),
		Usage:                  "Decentralize or die",
		UseShortOptionHandling: true,
		MutuallyExclusiveFlags: []cli.MutuallyExclusiveFlags{
			{
				Flags: [][]cli.Flag{
					{
						&cli.BoolFlag{
							Name:  "color",
							Usage: "force enable color output",
						},
					},
					{
						&cli.BoolFlag{
							Name:  "nocolor",
							Usage: "force disable color output",
						},
					},
				},
			},
		},
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "conf",
				Aliases: []string{"config", "c"},
				Usage:   "config file `path`",
				Value:   DEFAULT_CONFIG_PATH,
			},
			&cli.StringFlag{
				Name:  "writedefaultconf",
				Usage: "write default config to `path` and exit",
			},
			&cli.BoolFlag{
				Name:    "generate-authority-key",
				Aliases: []string{"genauthkey"},
				Usage:   "generate a static SV2 authority key",
			},
			&cli.StringFlag{
				Name:    "prof",
				Aliases: []string{"profile"},
				Usage:   "write cpu and memory profiles to `dir`",
			},
			&cli.StringFlag{
				Name:  "logfile",
				Usage: "write logs to `file`",
			},
			&cli.BoolFlag{
				Name:  "license",
				Usage: "print the GNU AGPL license.",
			},

			// env config overrides, same format as their related keys
			&cli.StringFlag{
				Name:    "POGOLO_HOST",
				Sources: cli.EnvVars("POGOLO_HOST"),
				Hidden:  true,
			},
			&cli.StringFlag{
				Name:    "POGOLO_AUTHORITY_KEYPAIR",
				Sources: cli.EnvVars("POGOLO_AUTHORITY_KEYPAIR"),
				Hidden:  true,
			},
			&cli.StringFlag{
				Name:    "BACKEND_HOST",
				Sources: cli.EnvVars("POGOLO_BACKEND_HOST"),
				Hidden:  true,
			},
			&cli.StringFlag{
				Name:    "BACKEND_RPCAUTH",
				Sources: cli.EnvVars("POGOLO_BACKEND_RPCAUTH"),
				Hidden:  true,
			},
			&cli.StringFlag{
				Name:    "BACKEND_ZMQHOST",
				Sources: cli.EnvVars("POGOLO_BACKEND_ZMQHOST"),
				Hidden:  true,
			},
			&cli.StringFlag{
				Name:    "BACKEND_IPCHOST",
				Sources: cli.EnvVars("POGOLO_BACKEND_IPCHOST"),
				Hidden:  true,
			},
		},
		ExitErrHandler: func(_ context.Context, _ *cli.Command, err error) {
			globalLogError(err.Error())
			var ec cli.ExitCoder
			if errors.As(err, &ec) {
				os.Exit(ec.ExitCode())
			}
			os.Exit(constants.EXIT_MISC)
		},
		Action: func(rootCtx context.Context, cmd *cli.Command) error {
			if cmd.Bool("color") {
				oigiki.NoColor = false
			} else if cmd.Bool("nocolor") {
				oigiki.NoColor = true
			}

			/// one-shot commands
			if cmd.Bool("license") {
				globalLog(string(embeddedLicense))
				return nil
			}
			if cmd.String("writedefaultconf") != "" {
				return WriteDefaultConfig(cmd.String("writedefaultconf"))
			}
			if cmd.Bool("generate-authority-key") {
				keypair := stratumv2.NewKeypair()
				bytes, _ := keypair.Encode()
				globalLog(fmt.Sprintf("{/}{bold}Authority Pubkey: {green}%s{/}\nSave this as {bluebright}[pogolo].authority_keypair{/bluebright} in your config file:\n\n{yellow}%x", stratumv2.SerializeAuthorityKey(keypair.PublicKey()), bytes))
				return nil
			}

			/// set defaults
			DeepCopyConfig(&conf, &DEFAULT_CONFIG)
			if passedConfig := cmd.String("conf"); passedConfig != "" && passedConfig != "none" {
				/// overwrite with user conf
				if err := LoadConfig(passedConfig, &conf); err != nil {
					/// dont like that i have to do these but oki
					decodeErr := &toml.DecodeError{}
					strictErr := &toml.StrictMissingError{}
					if errors.As(err, &decodeErr) {
						return cli.Exit(fmt.Sprintf("error decoding config:\n%s", decodeErr.String()), constants.EXIT_CONFIG)
					} else if errors.As(err, &strictErr) {
						return cli.Exit(fmt.Sprintf("unknown keys in config:\n%s", strictErr.String()), constants.EXIT_CONFIG)
					}
					/// fs error
					return cli.Exit(fmt.Sprintf("error loading config: %s", err), constants.EXIT_CONFIG)
				}
			}

			/// env overrides
			if host := cmd.String("BACKEND_HOST"); host != "" {
				conf.Backend.Host = host
			}
			if auth := cmd.String("BACKEND_RPCAUTH"); auth != "" {
				conf.Rpcauth = auth
			}
			if zmq := cmd.String("BACKEND_ZMQHOST"); zmq != "" {
				conf.ZMQHost = zmq
			}
			if ipc := cmd.String("BACKEND_IPCHOST"); ipc != "" {
				conf.IPCHost = ipc
			}
			if host := cmd.String("POGOLO_HOST"); host != "" {
				conf.Pogolo.Host = host
			}
			if authority := cmd.String("POGOLO_AUTHORITY_KEYPAIR"); authority != "" {
				conf.Pogolo.Sv2AuthorityKeypair = authority
			}

			/// create logfile
			if path := cmd.String("logfile"); path != "" {
				conf.LogFile = resolvePath(path)
			}
			if conf.LogFile != "" {
				file, err := os.Create(conf.LogFile)
				if err != nil {
					return err
				}
				logFile = file
			}

			globalLog(fmt.Sprintf("===<<{bold}{blue}%s {green}v%s{/green} - %s{/blue}{/bold}>>===", cmd.Name, VERSION, cmd.Usage))
			if profileDir := cmd.String("profile"); profileDir != "" {
				globalLog(fmt.Sprintf("{bold}{yellow}==<<!>=<<!>=<<!>>=<profiling>=<<!>=<<!>=<<!>>==\nwriting cpu.prof and mem.prof to: {green}%s", profileDir))
				profileFile, err := os.Create(filepath.Join(profileDir, "./cpu.prof"))
				if err != nil {
					return err
				}
				memProfFile, err := os.Create(filepath.Join(profileDir, "./mem.prof"))
				if err != nil {
					return err
				}
				pprof.StartCPUProfile(profileFile)
				defer pprof.WriteHeapProfile(memProfFile)
				defer pprof.StopCPUProfile()
			}

			/// start
			return startup(rootCtx)
		},
	}

	/// no need to handle any errors here, ExitErrHandler will do it
	app.Run(context.Background(), os.Args)
}

func startup(rootCtx context.Context) error {
	/// handle exit sigs
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	/// waitgroup for clean shutdown
	wg := &sync.WaitGroup{}
	defer wg.Wait()

	/// ditto for context, to kill clients cleanly
	ctx, cancel := context.WithCancel(rootCtx)
	defer cancel()

	/// init backend
	backendConnConf := &rpcclient.ConnConfig{
		Host:         conf.Backend.Host,
		DisableTLS:   true,
		HTTPPostMode: !conf.Websocket,
	}
	if conf.Websocket {
		backendConnConf.Endpoint = "ws"
	}
	if conf.Cookie != "" {
		backendConnConf.CookiePath = conf.Cookie
	} else if conf.Rpcauth != "" && strings.Contains(conf.Rpcauth, ":") {
		auth := strings.Split(conf.Rpcauth, ":")
		backendConnConf.User = auth[0]
		backendConnConf.Pass = auth[1]
	} else {
		return cli.Exit("did you forget to configure the backend auth? (no auth found)", constants.EXIT_CONFIG)
	}
	var err error
	submissionChan := make(chan blockSubmission, 5)
	backlog := make([]blockSubmission, 0, 3)
	var backlogLock sync.Mutex
	backlogClear := func() {
		backlogLock.Lock()
		pending := backlog
		backlog = make([]blockSubmission, 0, 3)
		backlogLock.Unlock()
		for _, submission := range pending {
			submissionChan <- submission
		}
	}

	globalLog("{yellow}connecting to backend...")
	backend, err = rpcclient.New(backendConnConf, &rpcclient.NotificationHandlers{
		OnClientConnected: backlogClear,
		/// we do not care
		OnFilteredBlockConnected: func(height int32, _ *wire.BlockHeader, _ []*btcutil.Tx) {
			/// ok we kinda care
			requestGBT()
		},
		OnFilteredBlockDisconnected: func(_ int32, _ *wire.BlockHeader) {},
		/// only needed for the backend.NotifyBlocks() call later
	})
	if err != nil {
		return cli.Exit(fmt.Sprintf("failed to connect to rpc: %s", err), constants.EXIT_BACKEND)
	}
	if conf.Backend.IPCHost != "" {
		conn, err := dialUnix(conf.Backend.IPCHost)
		if err != nil {
			return cli.Exit(fmt.Sprintf("failed to resolve ipc: %s", err), constants.EXIT_BACKEND)
		}
		ipc, err := ipc.NewClient(conn, ctx)
		if err != nil {
			return cli.Exit(fmt.Sprintf("failed to get ipc client: %s", err), constants.EXIT_BACKEND)
		}
		ipcBackend = ipc
		globalLog("{green}connected to ipc")
		defer ipc.Release()
	}

	chainInfo, err := backend.GetBlockChainInfo()
	if err != nil {
		return cli.Exit(fmt.Sprintf("failed to get chain info: %s", err), constants.EXIT_BACKEND)
	}

	switch chainInfo.Chain {
	case "mainnet", "main":
		{
			backendChainParams = &chaincfg.MainNetParams
		}
	case "test":
		{
			backendChainParams = &chaincfg.TestNet3Params
		}
	case "testnet4":
		{
			backendChainParams = &chaincfg.TestNet4Params
		}
	case "testnet5":
		{
			backendChainParams = &constants.TestNet5Params
		}
	case "regtest":
		{
			backendChainParams = &chaincfg.RegressionNetParams
		}
	case "signet":
		{
			backendChainParams = &chaincfg.SigNetParams
		}
	default:
		{
			return cli.Exit(fmt.Sprintf("what's a %q? (unknown backend chain)", chainInfo.Chain), constants.EXIT_BACKEND)
		}
	}

	globalLog(fmt.Sprintf("mining on {green}%s", backendChainParams.Name))

	/// decode the default mining address
	if conf.PoolAddress != "" {
		addr, err := address.DecodeAddress(conf.PoolAddress, backendChainParams)
		if err != nil {
			return cli.Exit(err.Error(), constants.EXIT_CONFIG)
		}
		defaultMiningAddr = addr
		globalLog(fmt.Sprintf("default mining address configured! mining to {green}%s", conf.PoolAddress))
	}

	if conf.Sv1Password != "" {
		globalLog(fmt.Sprintf("\"{green}%s{/green}\" set as stratum v1 password", conf.Sv1Password))
	}

	serverStartTime = time.Now()

	/// we don't care about auth cause we're on the lan
	if conf.Sv2AuthorityKeypair != "" {
		sv2AuthorityKeypair = &stratumv2.Keypair{}
		bytes, err := hex.DecodeString(conf.Sv2AuthorityKeypair)
		if err != nil {
			globalLogError(fmt.Sprintf("failed to decode authority keypair: %s", err))
			return err
		}
		if err := sv2AuthorityKeypair.Decode(bytes); err != nil {
			globalLogError(fmt.Sprintf("failed to decode authority keypair: %s", err))
			return err
		}
		globalLog(fmt.Sprintf("{green}%s{/green} set as sv2 authority pubkey", stratumv2.SerializeAuthorityKey(sv2AuthorityKeypair.PublicKey())))
	} else {
		sv2AuthorityKeypair = stratumv2.NewKeypair()
	}
	sv2StaticKeypair = stratumv2.NewKeypair()
	/// cert lasts like 600 years, lol
	sv2Cert, err = stratumv2.NewSignedCertificate(sv2AuthorityKeypair.Private, sv2StaticKeypair.PublicKey(), 0, uint32(time.Now().Unix()+(2<<28)))
	if err != nil {
		return err
	}

	conns := make(chan net.Conn, 50)

	/// init
	clients.Init()
	initAPI()

	/// start backend and connection routines before listening
	wg.Go(func() {
		if ipcBackend != nil {
			backendRoutineIPC(ctx, submissionChan, &backlog, &backlogLock, backlogClear)
		} else {
			backendRoutine(ctx, submissionChan, &backlog, &backlogLock, backlogClear)
		}
	})
	wg.Go(func() { connectionRoutine(conns, submissionChan, ctx) })

	/// start listening on configured interface or ip
	if conf.Interface != "" {
		inter, err := net.InterfaceByName(conf.Interface)
		if err != nil {
			return cli.Exit(fmt.Sprintf("error getting interface: %s", err), constants.EXIT_NET)
		}
		/// error if interface is down
		if inter.Flags&(net.FlagUp|net.FlagRunning) == 0 {
			return cli.Exit("the chosen interface isnt up and running!", constants.EXIT_NET)
		}
		addrs, err := inter.Addrs()
		if err != nil {
			return cli.Exit(fmt.Sprintf("error getting interface addrs: %s", err), constants.EXIT_NET)
		}
		if len(addrs) == 0 {
			return cli.Exit("the chosen interface has no addresses!", constants.EXIT_NET)
		}
		for _, addr := range addrs {
			addr := strings.Split(addr.String(), "/")[0]
			/// listen on link-local as well
			if strings.HasPrefix(addr, "fe80::") {
				addr += "%" + inter.Name
			}
			err = spawnListenerRoutine(ctx, addr, wg, conns)
			if err != nil {
				return err
			}
		}
	} else {
		/// is domain, lookup and listen on addrs
		if net.ParseIP(conf.Pogolo.Host) == nil {
			addrs, err := net.LookupHost(conf.Pogolo.Host)
			if err != nil {
				return cli.Exit(fmt.Sprintf("error looking up host %q: %s", conf.Pogolo.Host, err), constants.EXIT_NET)
			}
			for _, addr := range addrs {
				err = spawnListenerRoutine(ctx, addr, wg, conns)
				if err != nil {
					return err
				}
			}
		} else {
			/// listen on ip
			err := spawnListenerRoutine(ctx, conf.Pogolo.Host, wg, conns)
			if err != nil {
				return err
			}
		}
	}

	/// wait for exit
	<-sigs

	globalLog("\n{yellow}stopping")
	// cancel() /// kill everything before backend
	/// ws shutdown handler
	if conf.Backend.Websocket {
		globalLog("closing websocket")
		backend.Shutdown()
		backend.WaitForShutdown()
	}
	return nil
}

func spawnListenerRoutine(ctx context.Context, addr string, wg *sync.WaitGroup, conns chan<- net.Conn) error {
	listener, err := net.Listen("tcp", net.JoinHostPort(addr, strconv.Itoa(int(conf.Port))))
	if err != nil {
		return cli.Exit(fmt.Sprintf("error listening on addr %q: %s", addr, err), constants.EXIT_NET)
	}
	httpAddr := net.JoinHostPort(addr, strconv.Itoa(int(conf.HTTPPort)))
	wg.Go(func() {
		listenerRoutine(conns, listener, httpAddr, ctx)
	})
	return nil
}

// listens on one ip and sends connections down `conns`
func listenerRoutine(conns chan<- net.Conn, listener net.Listener, httpAddr string, ctx context.Context) {
	defer listener.Close()
	go func() {
		<-ctx.Done()
		listener.Close()
	}()

	go http.ListenAndServe(httpAddr, nil)
	globalLog(fmt.Sprintf("stratum listening on {green}stratum+tcp://%s{/green}\napi listening on {green}http://%s", listener.Addr(), httpAddr))

	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				{
					return
				}
			default:
				{
					println(err.Error())
					continue
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case conns <- conn:
		default:
		}
	}
}

// spawns clients
func connectionRoutine(conns <-chan net.Conn, submissionChan chan<- blockSubmission, ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			{
				return
			}
		case conn := <-conns:
			{
				/// no need for a pool, pogolo will likely never handle enough clients for it to matter
				client := createClient(conn, submissionChan)
				go client.Start(ctx)
			}
		}
	}
}

// handles templates, block notifications, and block submissions
func backendRoutine(ctx context.Context, submissionChan chan blockSubmission, backlog *[]blockSubmission, backlogMu *sync.Mutex, backlogClear func()) {
	getBlockCountPoll := func() {
		/// wait for the initial template
	busywait:
		/// wait for furst template to be made...
		for {
			select {
			case <-ctx.Done():
				{
					return
				}
			case <-time.After(time.Millisecond * time.Duration(conf.PollInterval)):
				{
					currTemplateLock.RLock()
					if currTemplate != nil {
						currTemplateLock.RUnlock()
						break busywait
					}
					currTemplateLock.RUnlock()
				}
			}
		}

		/// ...then update on height changes
		for {
			select {
			case <-ctx.Done():
				{
					return
				}
			case <-time.After(time.Millisecond * time.Duration(conf.PollInterval)):
				{
					if count, err := backend.GetBlockCount(); err == nil {
						currTemplateLock.RLock()
						chainGrew := count >= currTemplate.Height
						currTemplateLock.RUnlock()
						if chainGrew {
							requestGBT()
						}
					} else {
						globalLogError(err.Error())
					}
				}
			}
		}
	}

	/// wait for sync
	for conf.WaitForSync {
		select {
		case <-ctx.Done():
			{
				return
			}
		default:
		}
		req, err := backend.GetBlockChainInfo()
		if err != nil {
			globalLogError(fmt.Sprintf("error fetching GetBlockChainInfo: %s", err))
			time.Sleep(time.Millisecond * time.Duration(conf.PollInterval))
			continue
		}
		if !req.InitialBlockDownload && req.VerificationProgress >= 0.99 {
			break
		}
		globalLogError(fmt.Sprintf("waiting for backend to sync (%.2f%%)...", req.VerificationProgress*100))
		time.Sleep(time.Millisecond * time.Duration(conf.PollInterval))
	}

	/// block notifications
	pollDisabled := false /// for submissions
	if conf.Backend.Websocket {
		pollDisabled = true
		/// wait for new blocks to come in
		if err := backend.NotifyBlocks(); err != nil {
			globalLogError(fmt.Sprintf("error subscribing to block notifs: %s", err))
			globalLogError("{yellow}falling back to polling")
			go getBlockCountPoll()
		}
	} else if conf.ZMQHost != "" {
		/// implicitly add tcp:// as required by zmq4
		if !strings.HasPrefix(conf.ZMQHost, "tcp://") {
			conf.ZMQHost = "tcp://" + conf.ZMQHost
		}
		socket, err := createZMQSocket(conf.ZMQHost, ctx)
		if err != nil {
			globalLogError(fmt.Sprintf("failed to make zmq socket: %s", err))
			globalLogError("{yellow}falling back to polling")
			go getBlockCountPoll()
		} else {
			globalLog(fmt.Sprintf("connected to zmq at {green}%s", conf.ZMQHost))
			pollDisabled = true
			/// go, my zmq
			go zmqListener(socket)
		}
	} else {
		/// poll getblockcount
		go getBlockCountPoll()
	}

	/// block submissions
	go func() {
		for {
			/// furst come furst serve
			select {
			case <-ctx.Done():
				{
					return
				}
			case submission := <-submissionChan:
				{
					/// the non-coinbase transactions were serialized when the
					/// template was built; only the header and coinbase are new
					blockBytes := serializeSubmissionBlock(submission)
					result, err := backend.RawRequest("submitblock", []json.RawMessage{
						json.RawMessage(strconv.Quote(hex.EncodeToString(blockBytes))),
					})
					if err != nil {
						globalLogError(fmt.Sprintf("error from backend while submitting block: %s", err))
						backlogMu.Lock()
						*backlog = append(*backlog, submission)
						backlogMu.Unlock()
						continue
					}
					/// submitblock returns null on success and a rejection string otherwise
					if len(result) > 0 && string(result) != "null" {
						globalLogError(fmt.Sprintf("block rejected by backend: %s", result))
						continue
					}
					/// one day pogolo will win a block, reload, and win a second back to back
					/// im manifesting it now

					/// zmq and websocket fire on our blocks as well; skip here if enabled
					/// this is STUPID GRAAAAAAAAAAAAAAAAAH
					if !pollDisabled {
						requestGBT()
					}

					/// do vanity things
					client, ok := clients.Get(submission.ClientID)
					if !ok {
						/// ???
						/// fake info so its still stored
						client = &StratumClient{
							ID:       submission.ClientID,
							Nickname: "[disconnected]",
						}
					}
					shareHash := submission.Header.BlockHash()
					shareDiff := calcDifficulty(shareHash)
					solved := solvedBlock{
						Gopher:      client.Name(),
						Hash:        shareHash,
						Diff:        shareDiff,
						Height:      uint64(submission.Height),
						Nonce:       submission.Header.Nonce,
						Extranonce2: hex.EncodeToString(submission.Share.Extranonce2),
						Version:     submission.Header.Version,
						Timestamp:   uint64(submission.Header.Timestamp.Unix()),
					}
					foundBlocks = append(foundBlocks, solved)
					globalLog(fmt.Sprintf(
						"{bold}{green}=={yellow}[!]{/yellow}==<BL00K FOUND>=={yellow}[!]{/yellow}==<BL00K FOUND>=={yellow}[!]{/yellow}==<BL00K FOUND>=={yellow}[!]{/yellow}=={/bold}\n{/green}gopher: {green}%s{/green}\nhash: {green}%s{/green}\ndifficulty: {green}%s{/green}\nnonce: {green}%08x{/green}\nextranonce: {blue}%s{green}%x",
						client.Name(),
						shareHash,
						formatDifficulty(shareDiff),
						submission.Share.Nonce,
						client.ID,
						submission.Share.Extranonce2,
					))
					// log(fmt.Sprintf("%d %d", seeda, seedb))
				}
			}
		}
	}()

	/// queue initial job template fetch
	requestGBT()

	/// TODO: extend longpoll timeout upstream, add note upstream about longpoll hogging
	templateReq := &btcjson.TemplateRequest{
		Rules:        []string{"segwit"},
		Capabilities: []string{"proposal", "coinbasevalue"},
		Mode:         "template",
	}
	if backendChainParams.Name == "testnet5" {
		/// required for testnet5
		templateReq.Rules = append(templateReq.Rules, "consensuscleanup")
	}
	/// main gbt loop
	for {
		select {
		case <-ctx.Done():
			{
				return
			}
		case <-time.After(time.Second * time.Duration(conf.JobInterval)):
		/// shortcircuit
		case <-triggerGBT:
		}
		template, err := backend.GetBlockTemplate(templateReq)
		if err != nil {
			globalLogError(fmt.Sprintf("error fetching template: %s", err))
			continue
		}

		backlogClear()

		jobTemplate, err := CreateJobTemplate(template)
		if err != nil {
			globalLogError(fmt.Sprintf("error making job template: %s", err.Error()))
			continue
		}
		currTemplateLock.Lock()
		if currTemplate != nil && jobTemplate.Height > currTemplate.Height {
			globalLog(fmt.Sprintf("==//==<there are now {blue}%d{/blue} bl00ks in the chain!>==//==", currTemplate.Height))
		}
		currTemplate = jobTemplate
		currTemplateLock.Unlock()

		globalLog(fmt.Sprintf("==//==<the dig is mining on job {blue}%#x{/blue}!>==//==\n\ttxns: {blue}%d", currTemplate.ID, len(template.Transactions)))
		/// this gets shipped to each StratumClient to become a full MiningJob
		clients.NotifyAll(jobTemplate) /// this might take a while
	}
}

func backendRoutineIPC(ctx context.Context, submissionChan chan blockSubmission, backlog *[]blockSubmission, backlogMu *sync.Mutex, backlogClear func()) {
	var prevTip *chainhash.Hash /// waittipchanged returns immediately on nil
	/// use that to trigger the furst job
	jobInterval := float64(time.Duration(conf.JobInterval) * time.Second / time.Millisecond)

	/// block submissions
	go func() {
		for {
			/// furst come furst serve
			select {
			case <-ctx.Done():
				{
					return
				}
			case submission := <-submissionChan:
				{
					success, reason, err := ipcBackend.SubmitBlock(serializeSubmissionBlock(submission))
					if err != nil {
						globalLogError(fmt.Sprintf("error from backend while submitting block: %s", err))
						backlogMu.Lock()
						*backlog = append(*backlog, submission)
						backlogMu.Unlock()
						continue
					}
					/// submitblock returns true on success and a rejection string otherwise
					if !success {
						globalLogError(fmt.Sprintf("block rejected by backend: %s", reason))
						continue
					}

					/// do vanity things
					client, ok := clients.Get(submission.ClientID)
					if !ok {
						/// ???
						/// fake info so its still stored
						client = &StratumClient{
							ID:       submission.ClientID,
							Nickname: "[disconnected]",
						}
					}
					shareHash := submission.Header.BlockHash()
					shareDiff := calcDifficulty(shareHash)
					solved := solvedBlock{
						Gopher:      client.Name(),
						Hash:        shareHash,
						Diff:        shareDiff,
						Height:      uint64(submission.Height),
						Nonce:       submission.Header.Nonce,
						Extranonce2: hex.EncodeToString(submission.Share.Extranonce2),
						Version:     submission.Header.Version,
						Timestamp:   uint64(submission.Header.Timestamp.Unix()),
					}
					foundBlocks = append(foundBlocks, solved)
					globalLog(fmt.Sprintf(
						"{bold}{green}=={yellow}[!]{/yellow}==<BL00K FOUND>=={yellow}[!]{/yellow}==<BL00K FOUND>=={yellow}[!]{/yellow}==<BL00K FOUND>=={yellow}[!]{/yellow}=={/bold}\n{/green}gopher: {green}%s{/green}\nhash: {green}%s{/green}\ndifficulty: {green}%s{/green}\nnonce: {green}%08x{/green}\nextranonce: {blue}%s{green}%x",
						client.Name(),
						shareHash,
						formatDifficulty(shareDiff),
						submission.Share.Nonce,
						client.ID,
						submission.Share.Extranonce2,
					))
					// log(fmt.Sprintf("%d %d", seeda, seedb))
				}
			}
		}
	}()

	for {
		/// we dont need anything else! wheeeeee
		select {
		case <-ctx.Done():
			{
				return
			}
		default:
		}
		tip, err := ipcBackend.WaitTipChanged(prevTip, jobInterval)
		if err != nil {
			if exc.IsType(err, exc.Disconnected) {
				for {
					select {
					case <-ctx.Done():
						{
							return
						}
					default:
					}
					_, err = backend.GetBlockCount()
					if err == nil {
						conn, err := dialUnix(conf.Backend.IPCHost)
						if err != nil {
							globalLogError(fmt.Sprintf("tried to reconnect to ipc, but got error: %s\nyou are now dead in the water!", err))
							os.Exit(constants.EXIT_BACKEND)
							return
						}
						err = ipcBackend.Reconnect(conn)
						if err != nil {
							globalLogError(fmt.Sprintf("tried to reconnect to ipc, but got error: %s\nyou are now dead in the water!", err))
							os.Exit(constants.EXIT_BACKEND)
							return
						}
						globalLogError("{green}reconnected to ipc")
						backlogClear() /// wait for the backlog to clear before creating new template
						break
					}
					globalLogError("ipc disconnected, waiting for backend...")
					time.Sleep(time.Millisecond * time.Duration(conf.PollInterval))
				}
			} else {
				e, ok := err.(*exc.Exception)
				/// im killing myself
				if ok && e.Type == exc.Failed && e.Cause.Error() == "mining.capnp:Mining.waitTipChanged: context canceled" {
					return
				}
				globalLogError(fmt.Sprintf("error waiting for next job: %s", err))
				time.Sleep(time.Millisecond * time.Duration(conf.PollInterval))
			}
			continue
		}
		prevTip = &tip.Hash
		tmpl, err := ipcBackend.GetBlockTemplate()
		if err != nil {
			globalLogError(fmt.Sprintf("error fetching job template: %s", err.Error()))
			time.Sleep(time.Millisecond * time.Duration(conf.PollInterval))
			continue
		}
		jobTemplate, err := CreateJobTemplateFromIPC(tmpl)
		if err != nil {
			globalLogError(fmt.Sprintf("error making job template: %s", err.Error()))
			tmpl.Release()
			time.Sleep(time.Millisecond * time.Duration(conf.PollInterval))
			continue
		}
		/// manual inlining
		currTemplateLock.Lock()
		if currTemplate != nil && jobTemplate.Height > currTemplate.Height {
			globalLog(fmt.Sprintf("==//==<there are now {blue}%d{/blue} bl00ks in the chain!>==//==", currTemplate.Height))
		}
		currTemplate = jobTemplate
		currTemplateLock.Unlock()

		globalLog(fmt.Sprintf("==//==<the dig is mining on job {blue}%#x{/blue}!>==//==\n\ttxns: {blue}%d", currTemplate.ID, jobTemplate.NumTxns-1))
		clients.NotifyAll(jobTemplate)
		tmpl.Release()
	}
}
