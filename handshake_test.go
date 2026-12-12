package client

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/go-mclib/data"
	"github.com/go-mclib/data/packets"
	"github.com/go-mclib/protocol/crypto"
	jp "github.com/go-mclib/protocol/javaproto"
	ns "github.com/go-mclib/protocol/javaproto/wire"
)

func TestTransferCarriesPropertiesAndCookies(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	deadline := time.Now().Add(5 * time.Second)
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	c := New(listener.Addr().String(), "Steve", false)
	c.MaxReconnectAttempts = 0
	c.AllowTransfer = func(h string, p uint16) bool { return h == "127.0.0.1" && int(p) == port }
	done := make(chan error, 1)
	go func() { done <- c.ConnectAndStart(t.Context()) }()
	accept := func() (*jp.Conn, packets.C2SIntention) {
		t.Helper()
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		s := jp.NewConn(conn)
		var intent packets.C2SIntention
		readLoginReply(t, s, &intent)
		readLoginReply(t, s, &packets.C2SHello{})
		return s, intent
	}
	s, intent := accept()
	if intent.Intent != 2 {
		t.Fatalf("initial intent %d", intent.Intent)
	}
	if err := s.WritePacket(&packets.S2CLoginFinished{Profile: packets.GameProfile{Name: "Steve"}}); err != nil {
		t.Fatal(err)
	}
	readLoginReply(t, s, &packets.C2SLoginAcknowledged{})
	readLoginReply(t, s, &packets.C2SCustomPayloadConfiguration{})
	readLoginReply(t, s, &packets.C2SCustomPayloadConfiguration{})
	readLoginReply(t, s, &packets.C2SClientInformationConfiguration{})
	if err := s.WritePacket(&packets.S2CStoreCookieConfiguration{Key: "test:cookie", Payload: []byte{7, 9}}); err != nil {
		t.Fatal(err)
	}
	if err := s.WritePacket(&packets.S2CTransferConfiguration{Host: "127.0.0.1", Port: ns.VarInt(port), Properties: map[ns.String]ns.String{"test": "a&b", "_o": "untrusted"}}); err != nil {
		t.Fatal(err)
	}
	s, intent = accept()
	if intent.Intent != 3 || intent.ServerAddress != "127.0.0.1?test=a%26b" {
		t.Fatalf("transfer intent: %+v", intent)
	}
	if err := s.WritePacket(&packets.S2CCookieRequestLogin{Key: "test:cookie"}); err != nil {
		t.Fatal(err)
	}
	var cookie packets.C2SCookieResponseLogin
	readLoginReply(t, s, &cookie)
	if !cookie.Payload.Present || !bytes.Equal(cookie.Payload.Value, []byte{7, 9}) {
		t.Fatalf("cookie: %+v", cookie)
	}
	if err := c.Disconnect(true); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestLoginCodecSwitch(t *testing.T) {
	for _, combined := range []bool{false, true} {
		name := "separate"
		if combined {
			name = "combined"
		}
		t.Run(name, func(t *testing.T) {
			c := New("unused", "Steve", false)
			if err := c.initializeAuth(t.Context()); err != nil {
				t.Fatal(err)
			}
			local, remote := net.Pipe()
			defer remote.Close()
			if err := remote.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			sim := NewSimulator(c)
			sim.Connect(local, jp.StateLogin)
			defer sim.Disconnect()
			done := make(chan error, 1)
			go func() {
				defer local.Close()
				for c.State() == jp.StateLogin {
					pkt, err := c.Conn().ReadWirePacket()
					if err == nil {
						err = c.handleLogin(t.Context(), pkt)
					}
					if err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			server := jp.NewConn(remote)
			negotiateLogin(t, server, combined)
			for _, channel := range []ns.Identifier{"minecraft:brand", "minecraft:mod_list"} {
				var payload packets.C2SCustomPayloadConfiguration
				readLoginReply(t, server, &payload)
				if payload.Channel != channel || channel == "minecraft:mod_list" && !bytes.Equal(payload.Data, []byte{0}) {
					t.Fatalf("expected %s, got %+v", channel, payload)
				}
			}
			readLoginReply(t, server, &packets.C2SClientInformationConfiguration{})
			if err := <-done; err != nil || c.State() != jp.StateConfiguration {
				t.Fatalf("login ended in %v: %v", c.State(), err)
			}
		})
	}
}

func readLoginReply(t *testing.T, conn *jp.Conn, p jp.Packet) {
	t.Helper()
	wire, err := conn.ReadWirePacket()
	if err != nil {
		t.Fatalf("read %T: %v", p, err)
	}
	if err := wire.ReadInto(p); err != nil {
		t.Fatalf("decode %T: %v", p, err)
	}
}

func negotiateLogin(t *testing.T, server *jp.Conn, combined bool) {
	t.Helper()
	// Announce compression early to catch clients switching before the ack.
	threshold := 0
	if err := server.WritePacket(&packets.S2CSetupCompression{Threshold: ns.VarInt(threshold)}); err != nil {
		t.Fatal(err)
	}
	exchange, err := crypto.NewKeyExchange()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.WritePacket(&packets.S2CKey{Salt: -5, ServerID: "server", ServerKey: exchange.PublicKey}); err != nil {
		t.Fatal(err)
	}
	var reply packets.C2SKey
	readLoginReply(t, server, &reply)
	keys, err := exchange.ServerKeys(reply.ClientKey, reply.Signature, crypto.LoginParams{
		Salt: -5, ServerID: "server", ClientName: "Steve", ProtocolVersion: data.ProtocolVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	flags := ns.Uint8(packets.OptionCompression)
	if combined {
		flags |= packets.OptionEncryption
	} else {
		if err := server.WritePacket(&packets.S2CApplyOptions{Options: packets.OptionEncryption}); err != nil {
			t.Fatal(err)
		}
		readLoginReply(t, server, &packets.C2SOptionsApplied{})
		if err := server.ApplyOptions(nil, keys, nil); err != nil {
			t.Fatal(err)
		}
		keys = nil
	}
	if err := server.WritePacket(&packets.S2CLoginFinished{Profile: packets.GameProfile{Name: "Steve"}, Options: flags}); err != nil {
		t.Fatal(err)
	}
	readLoginReply(t, server, &packets.C2SLoginAcknowledged{})
	if err := server.ApplyOptions(nil, keys, &threshold); err != nil {
		t.Fatal(err)
	}
}

func TestIntentHostProperties(t *testing.T) {
	address, properties, err := parseServerAddress("a+b@host?tag=old&tag=new&_o=spoof&filter=a%26b")
	if err != nil || address != "host" {
		t.Fatalf("dial address %q, %v", address, err)
	}
	if got := intentHost(address, properties, "backend", "25566"); got != "backend?_id=a%2Bb&_o=host%3A25565&filter=a%26b&tag=new" {
		t.Fatalf("SRV intent host = %q", got)
	}
	if got := intentHost(address, properties, "host", "25565"); got != "host?_id=a%2Bb&filter=a%26b&tag=new" {
		t.Fatalf("direct intent host = %q", got)
	}
}
