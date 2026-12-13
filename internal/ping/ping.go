package ping

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"charm.land/log/v2"
	"github.com/jamesog/iptoasn"
	"github.com/mcstatus-io/mcutil/v4/proto"
	"github.com/mcstatus-io/mcutil/v4/status"
	"github.com/mcstatus-io/mcutil/v4/util"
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

func resolveJavaSRV(hostname string) (string, uint16) {
	if net.ParseIP(hostname) != nil {
		return hostname, util.DefaultJavaPort
	}
	record, err := util.LookupSRV(hostname)
	if err != nil || record == nil {
		return hostname, util.DefaultJavaPort
	}
	return record.Target, record.Port
}

func writePacket(w io.Writer, packet *bytes.Buffer) error {
	if err := proto.WriteVarInt(int32(packet.Len()), w); err != nil {
		return err
	}
	_, err := packet.WriteTo(w)
	return err
}

// Hand-rolled instead of status.Modern, which fails the whole ping when it cannot parse the MOTD.
// https://minecraft.wiki/w/Java_Edition_protocol/Server_List_Ping
func javaPlayerCount(ctx context.Context, hostname string, port uint16) (*int64, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(hostname, strconv.Itoa(int(port))))
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}

	handshake := &bytes.Buffer{}
	proto.WriteVarInt(0x00, handshake)
	proto.WriteVarInt(-1, handshake)
	proto.WriteString(hostname, handshake)
	binary.Write(handshake, binary.BigEndian, port)
	proto.WriteVarInt(1, handshake)
	if err := writePacket(conn, handshake); err != nil {
		return nil, err
	}
	if err := writePacket(conn, bytes.NewBuffer([]byte{0x00})); err != nil {
		return nil, err
	}

	reader := io.LimitReader(conn, 1<<20)
	if _, err := proto.ReadVarInt(reader); err != nil {
		return nil, err
	}
	packetID, err := proto.ReadVarInt(reader)
	if err != nil {
		return nil, err
	}
	if packetID != 0x00 {
		return nil, fmt.Errorf("unexpected status packet id 0x%02X", packetID)
	}
	data, err := proto.ReadString(reader)
	if err != nil {
		return nil, err
	}

	var statusResponse struct {
		Players struct {
			Online *int64 `json:"online"`
		} `json:"players"`
	}
	if err := json.Unmarshal(data, &statusResponse); err != nil {
		return nil, err
	}
	return statusResponse.Players.Online, nil
}

func queryOne(edition, name, queryHostname string) *Result {
	executionTimer := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()

	resolvedHostname := queryHostname
	var playercount *int64

	switch edition {
	case EditionJava:
		connectHostname, connectPort := resolveJavaSRV(queryHostname)
		online, err := javaPlayerCount(ctx, connectHostname, connectPort)
		if err != nil {
			log.Error("failed to get response: "+err.Error(), "edition", edition, "hostname", queryHostname)
			return nil
		}
		playercount = online
		resolvedHostname = connectHostname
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
