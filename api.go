package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"strconv"
	"time"

	"git.0xf0xx0.eth.limo/0xf0xx0/stratumv2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// api server

const API_PFX = "/api"
const API_VER = 1
const METRICS_NAMESPACE = "pogolo"

//go:embed openapi.yaml
var embeddedSwagger []byte

//go:embed LICENSE
var embeddedLicense []byte

type detailedWorkerInfo struct {
	Extranonce1     string  `json:"extranonce1"`
	Address         string  `json:"address"`
	Nickname        string  `json:"nickname"`
	UserAgent       string  `json:"userAgent"`
	AcceptedShares  uint64  `json:"sharesAccepted"`
	RejectedShares  uint64  `json:"sharesRejected"`
	Hashrate        float64 `json:"hashrate"`
	BestDiff        float64 `json:"bestDifficulty"`
	TargetDiff      float64 `json:"targetDifficulty"`
	AvgShareTime    float64 `json:"averageShareTime"`
	Uptime          uint64  `json:"uptime"`
	ProtocolVersion uint8   `json:"protocolVersion"`
	ChannelType     string  `json:"channelType,omitempty"`
}

// only the neccesary details
type miniWorkerInfo struct {
	UserAgent       string `json:"userAgent"`
	Extranonce1     string `json:"extranonce1"`
	ProtocolVersion uint8  `json:"protocolVersion"`
}
type getInfoRes struct {
	BlockHeight   uint64           `json:"blockHeight"`
	TotalWorkers  uint64           `json:"totalGophers"`
	TotalHashrate float64          `json:"totalHashrate"`
	BestDiff      float64          `json:"bestDifficulty"`
	NetworkDiff   float64          `json:"networkDifficulty"`
	Tag           string           `json:"tag"`
	AuthorityKey  string           `json:"authorityPubkey"`
	ActiveChain   string           `json:"activeChain"`
	Version       string           `json:"version"`
	Uptime        uint64           `json:"uptime"`
	CurrentJob    jobInfo          `json:"currentJob"`
	Workers       []miniWorkerInfo `json:"gophers"`
	BlocksFound   []solvedBlock    `json:"blocksFound"`
}
type jobInfo struct {
	ID       string `json:"id"`
	TxnCount uint64 `json:"transactionCount"`
	Subsidy  int64  `json:"subsidy"`
}

// stores solved block info
type solvedBlock struct {
	Hash        chainhash.Hash `json:"hash"`
	Height      uint64         `json:"height"`
	Diff        float64        `json:"difficulty"`
	Gopher      string         `json:"gopher"`
	Nonce       uint32         `json:"nonce"`
	Extranonce2 string         `json:"extranonce2"`
	Version     int32          `json:"version"`
	Timestamp   uint64         `json:"timestamp"`
}
type pogoloMetrics struct {
	TotalWorkers   prometheus.Gauge
	TotalHashrate  prometheus.Gauge
	BestDiff       prometheus.Gauge
	Uptime         prometheus.Gauge
	TemplateHeight prometheus.Gauge
	BlocksFound    prometheus.Gauge
}

func initAPI() {
	pfx := fmt.Sprintf("GET %s/v%d", API_PFX, API_VER)
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(collectors.WithGoCollectorRuntimeMetrics(
			collectors.MetricsGC,
			collectors.MetricsMemory,
			collectors.MetricsScheduler,
		)),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{Namespace: "pogolo"}),
	)
	metrics := &pogoloMetrics{
		TotalWorkers: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Namespace: METRICS_NAMESPACE,
			Name:      "total_workers",
			Help:      "Number of gophers connected to the pool",
		}),
		TotalHashrate: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Namespace: METRICS_NAMESPACE,
			Name:      "total_hashrate",
			Help:      "Total hashrate of all gophers connected to the pool",
		}),
		BestDiff: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Namespace: METRICS_NAMESPACE,
			Name:      "best_diff",
			Help:      "Best difficulty achieved by a gopher",
		}),
		Uptime: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Namespace: METRICS_NAMESPACE,
			Name:      "uptime",
			Help:      "Total uptime of the pool",
		}),
		TemplateHeight: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Namespace: METRICS_NAMESPACE,
			Name:      "template_height",
			Help:      "Current template height",
		}),
		BlocksFound: promauto.With(reg).NewGauge(prometheus.GaugeOpts{
			Namespace: METRICS_NAMESPACE,
			Name:      "blocks_found",
			Help:      "Total number of blocks found",
		}),
	}
	http.HandleFunc(pfx+"/info", getInfo)
	http.HandleFunc(pfx+"/gophers", getAllWorkerInfo)
	http.HandleFunc(pfx+"/gophers/{idOrNickname}", getWorkerInfo)

	/// embedded files
	http.HandleFunc("GET /license.txt", func(res http.ResponseWriter, req *http.Request) {
		res.Header().Set("Content-Type", "text/plain")
		writeResponse(res, 0, embeddedLicense)
	})
	http.HandleFunc("GET /openapi.yaml", func(res http.ResponseWriter, req *http.Request) {
		res.Header().Set("Content-Type", "application/yaml")
		writeResponse(res, 0, embeddedSwagger)
	})

	promHandler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{
		Timeout:           5 * time.Second,
		EnableOpenMetrics: true,
		CoalesceGather:    true, // ensure callers only trigger one gather
		OfferedCompressions: []promhttp.Compression{
			promhttp.Identity,
			promhttp.Gzip,
			promhttp.Zstd,
		},
	})
	http.HandleFunc("GET /metrics", func(res http.ResponseWriter, req *http.Request) {
		allClientStats := clients.AllStats()
		allClientsLen := len(allClientStats)
		hashrateSum := float64(0)
		bestDiff := float64(0)
		for _, stats := range allClientStats {
			bestDiff = max(bestDiff, stats.bestDiff)
			hashrateSum += stats.HashrateH()
		}

		metrics.Uptime.Set(time.Since(serverStartTime).Seconds())
		metrics.TemplateHeight.Set(float64(currTemplateID))
		metrics.TotalWorkers.Set(float64(allClientsLen))
		metrics.TotalHashrate.Set(hashrateSum)
		metrics.BestDiff.Set(bestDiff)
		metrics.BlocksFound.Set(float64(len(foundBlocks)))
		promHandler.ServeHTTP(res, req)
	})

	/// default handlers
	http.HandleFunc("GET /", func(res http.ResponseWriter, _ *http.Request) {
		writeError(res, http.StatusNotFound, "nothing to see here, move along $citizen")
	})
	http.HandleFunc("/", func(res http.ResponseWriter, _ *http.Request) {
		writeError(res, http.StatusMethodNotAllowed, "method not allowed")
	})
}

func getInfo(res http.ResponseWriter, req *http.Request) {
	allClients := clients.All()
	workerStats := make([]miniWorkerInfo, len(allClients))
	hashrateSum := float64(0)
	bestDiff := float64(0)
	for idx, client := range allClients {
		workerStats[idx] = miniWorkerInfo{
			UserAgent:       client.UserAgent,
			Extranonce1:     client.ID.String(),
			ProtocolVersion: client.protocol,
		}
		bestDiff = max(bestDiff, client.stats.bestDiff)
		hashrateSum += client.stats.HashrateH()
	}
	for _, bl00k := range foundBlocks {
		bestDiff = max(bestDiff, bl00k.Diff)
	}
	authorityKey := ""
	if sv2AuthorityKeypair != nil {
		authorityKey = stratumv2.SerializeAuthorityKey(sv2AuthorityKeypair.PublicKey())
	}
	currTemplateLock.RLock()
	tmpl := currTemplate
	currTemplateLock.RUnlock()
	if tmpl == nil {
		/// skip block height and avoid nil pointer deref
		/// also skip found blocks cause if currTemplate is nil the backend node
		/// hasnt fully inited
		marshalAndWrite(res, getInfoRes{
			Uptime:       uint64(time.Since(serverStartTime).Seconds()),
			Workers:      workerStats,
			Tag:          conf.Tag,
			TotalWorkers: uint64(len(allClients)),
			Version:      VERSION,
			AuthorityKey: authorityKey,
			BlocksFound:  []solvedBlock{},
			CurrentJob:   jobInfo{},
		})
		return
	}
	marshalAndWrite(res, getInfoRes{
		Uptime:        uint64(time.Since(serverStartTime).Seconds()),
		Workers:       workerStats,
		Tag:           conf.Tag,
		TotalHashrate: hashrateSum / 1e6,
		BestDiff:      bestDiff,
		TotalWorkers:  uint64(len(allClients)),
		BlockHeight:   uint64(currTemplate.Height),
		BlocksFound:   foundBlocks,
		NetworkDiff:   currTemplate.NetworkDiff,
		Version:       VERSION,
		ActiveChain:   backendChainParams.Name,
		AuthorityKey:  authorityKey,
		CurrentJob: jobInfo{
			ID:       strconv.FormatUint(currTemplate.ID, 16),
			TxnCount: currTemplate.NumTxns - 1, // -1 cause it includes coinbase
			Subsidy:  currTemplate.Subsidy,
		},
	})
}

func getAllWorkerInfo(res http.ResponseWriter, req *http.Request) {
	workers := clients.All()
	info := make([]detailedWorkerInfo, len(workers))
	for idx, worker := range workers {
		chanType := ""
		if worker.protocol == 2 {
			if worker.extendedChannel {
				chanType = "extended"
			} else {
				chanType = "standard"
			}
		}

		info[idx] = detailedWorkerInfo{
			Address:         worker.User.EncodeAddress(),
			Nickname:        worker.Nickname,
			UserAgent:       worker.UserAgent,
			Extranonce1:     worker.ID.String(),
			Hashrate:        worker.stats.HashrateMH(),
			TargetDiff:      worker.TargetDifficulty,
			BestDiff:        worker.stats.bestDiff,
			AcceptedShares:  worker.stats.sharesAccepted,
			RejectedShares:  worker.stats.sharesRejected,
			Uptime:          worker.stats.Uptime(),
			AvgShareTime:    worker.stats.avgSubmissionDelta,
			ProtocolVersion: worker.protocol,
			ChannelType:     chanType,
		}
	}
	marshalAndWrite(res, info)
}

// Takes a name (id or worker name) and returns a snapshot of the matching client, if any
func getWorkerInfo(res http.ResponseWriter, req *http.Request) {
	name := req.PathValue("idOrNickname")
	worker, found := clients.Find(name)
	if !found {
		globalLogError(fmt.Sprintf("failed to find gopher %q", name))
		writeError(res, http.StatusNotFound, "failed to find gopher")
		return
	}

	info := detailedWorkerInfo{
		Address:         worker.User.EncodeAddress(),
		Nickname:        worker.Nickname,
		UserAgent:       worker.UserAgent,
		Extranonce1:     worker.ID.String(),
		Hashrate:        worker.stats.HashrateMH(),
		TargetDiff:      worker.TargetDifficulty,
		BestDiff:        worker.stats.bestDiff,
		AcceptedShares:  worker.stats.sharesAccepted,
		RejectedShares:  worker.stats.sharesRejected,
		Uptime:          worker.stats.Uptime(),
		AvgShareTime:    worker.stats.avgSubmissionDelta,
		ProtocolVersion: worker.protocol,
	}
	marshalAndWrite(res, info)
}

func writeError(res http.ResponseWriter, code int, msg string) error {
	if msg != "" {
		res.Header().Set("Content-Type", "application/json")
		return writeResponse(res, code, fmt.Appendf(nil, `{"error":%q}`, msg))
	}
	res.WriteHeader(code)
	return nil
}
func marshalAndWrite(res http.ResponseWriter, v any) error {
	x, err := json.Marshal(v)
	if err != nil {
		writeError(res, http.StatusInternalServerError, "")
		return err
	}
	res.Header().Set("Content-Type", "application/json")
	return writeResponse(res, 0, x)
}

func writeResponse(res http.ResponseWriter, code int, x []byte) error {
	res.Header().Set("Server", NAME+"/"+VERSION)
	res.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	res.Header().Set("Content-Length", strconv.Itoa(len(x)))
	res.Header()["Date"] = nil
	if code > 0 {
		res.WriteHeader(code)
	}
	_, err := res.Write(x)
	return err
}
