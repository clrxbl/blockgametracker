package ping

import (
	"context"
	"net"
	"strconv"
	"sync"
	"time"

	"charm.land/log/v2"
	"github.com/jamesog/iptoasn"
	"github.com/mcstatus-io/mcutil/v4/status"
	gocache "github.com/patrickmn/go-cache"

	"mcstatus-exporter/internal/config"
)

const (
	EditionJava    = "java"
	EditionBedrock = "bedrock"
)

type Result struct {
	Edition      string
	Name         string
	QueryAddress string
	ASNum        uint32
	ASName       string
	PlayerCount  *int64
	Time         time.Time
}

var asnCache = gocache.New(1*time.Hour, 10*time.Minute)

func lookupASN(ip net.IP) iptoasn.IP {
	key := ip.String()
	if cached, ok := asnCache.Get(key); ok {
		return cached.(iptoasn.IP)
	}

	log.Info("performing uncached asn lookup", "ip", key)
	result, err := iptoasn.LookupIP(key)
	if err != nil {
		log.Error("unable to resolve asn", "ip", key, "err", err)
		return iptoasn.IP{ASName: "N/A", IP: key}
	}
	asnCache.SetDefault(key, result)
	return result
}

func queryOne(edition, name, queryHostname string) *Result {
	executionTimer := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()

	resolvedHostname := queryHostname
	var playercount *int64

	switch edition {
	case EditionJava:
		response, err := status.Modern(ctx, queryHostname, 25565)
		if err != nil {
			log.Error("failed to get response: "+err.Error(), "edition", edition, "hostname", queryHostname)
			return nil
		}
		playercount = response.Players.Online
		if response.SRVRecord != nil {
			resolvedHostname = response.SRVRecord.Host
		}
	case EditionBedrock:
		response, err := status.Bedrock(ctx, queryHostname, 19132)
		if err != nil {
			log.Error("failed to get response: "+err.Error(), "edition", edition, "hostname", queryHostname)
			return nil
		}
		playercount = response.OnlinePlayers
	default:
		panic("unknown edition: " + edition)
	}

	resolvedIP, err := net.LookupIP(resolvedHostname)
	if err != nil {
		log.Error(err.Error(), "hostname", resolvedHostname)
		return nil
	}

	ip := lookupASN(resolvedIP[0])

	log.Debug("resolved", "hostname", resolvedHostname, "ip", ip.IP, "asn", ip.ASNum)

	pc := "N/A"
	if playercount != nil {
		pc = strconv.FormatInt(*playercount, 10)
	}
	log.Info("finished querying server", "edition", edition, "name", name, "players", pc, "execTimeMs", time.Since(executionTimer).Milliseconds())

	return &Result{
		Edition:      edition,
		Name:         name,
		QueryAddress: queryHostname,
		ASNum:        ip.ASNum,
		ASName:       ip.ASName,
		PlayerCount:  playercount,
		Time:         time.Now(),
	}
}

// QueryAll pings every enabled server across both editions concurrently and
// returns all successful results. Failed pings are logged and omitted.
func QueryAll(cfg config.Config) []Result {
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results []Result
	)

	dispatch := func(servers []config.Server, edition string) {
		for _, server := range servers {
			if server.Disabled {
				continue
			}
			wg.Add(1)
			go func(s config.Server) {
				defer wg.Done()
				r := queryOne(edition, s.Name, s.Address)
				if r == nil {
					return
				}
				mu.Lock()
				results = append(results, *r)
				mu.Unlock()
			}(server)
		}
	}

	dispatch(cfg.Java, EditionJava)
	dispatch(cfg.Bedrock, EditionBedrock)
	wg.Wait()

	return results
}
