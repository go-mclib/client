package client

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-mclib/data"
	"github.com/go-mclib/data/packetids"
	"github.com/go-mclib/data/packets"
	"github.com/go-mclib/protocol/crypto"
	jp "github.com/go-mclib/protocol/javaproto"
	ns "github.com/go-mclib/protocol/javaproto/wire"
)

const (
	intentLogin    ns.VarInt = 2
	intentTransfer ns.VarInt = 3
)

type transferTarget struct {
	address    string
	properties url.Values
	cookies    map[ns.Identifier]ns.ByteArray
}

func (l *link) cookie(key ns.Identifier) ns.PrefixedOptional[ns.ByteArray] {
	value, ok := l.cookies[key]
	return ns.PrefixedOptional[ns.ByteArray]{Present: ok, Value: value}
}

func (l *link) storeCookie(key ns.Identifier, value ns.ByteArray) {
	if l.cookies == nil {
		l.cookies = make(map[ns.Identifier]ns.ByteArray)
	}
	l.cookies[key] = value
}

func (c *Client) transferTo(host string, port int, properties map[ns.String]ns.String) {
	if c.TreatTransferAsDisconnect || c.AllowTransfer == nil || host == "" || port < 1 || port > 65535 ||
		strings.ContainsAny(host, "?@/\x00") || !c.AllowTransfer(host, uint16(port)) {
		_ = c.Disconnect(false)
		return
	}
	query := make(url.Values, len(properties))
	for k, v := range properties {
		query.Set(string(k), string(v))
	}
	l := c.Session().link
	l.next = &transferTarget{address: net.JoinHostPort(host, strconv.Itoa(port)), properties: query, cookies: l.cookies}
}

// chatSessionSender starts signed chat when play begins on an encrypted connection.
type chatSessionSender interface {
	SendChatSessionData() error
}

// parseServerAddress separates [id@]host[:port][?properties] before DNS lookup.
func parseServerAddress(input string) (string, url.Values, error) {
	var properties url.Values
	if i := strings.LastIndexByte(input, '?'); i >= 0 {
		var err error
		properties, err = url.ParseQuery(input[i+1:])
		if err != nil {
			return "", nil, fmt.Errorf("server properties: %w", err)
		}
		for key, values := range properties {
			properties[key] = values[len(values)-1:]
		}
		input = input[:i]
	}
	if id, address, ok := strings.Cut(input, "@"); ok {
		if properties == nil {
			properties = make(url.Values)
		}
		properties.Set("_id", id)
		input = address
	}
	return input, properties, nil
}

// intentHost preserves the original destination when SRV changes the address.
// Only the resolver can set _o, not the user-supplied query.
func intentHost(address string, properties url.Values, host, port string) string {
	originalHost, originalPort, err := net.SplitHostPort(address)
	if err != nil {
		originalHost, originalPort = address, "25565"
	}
	properties.Del("_o")
	if host != originalHost || port != originalPort {
		if properties == nil {
			properties = make(url.Values)
		}
		properties.Set("_o", originalHost+":"+originalPort)
	}
	if len(properties) == 0 {
		return host
	}
	return host + "?" + properties.Encode()
}

// startLogin sends the handshake and login start on a new connection.
func (c *Client) startLogin(host string, intent ns.VarInt) error {
	s := c.Session()
	_, port := s.ResolvedAddr()
	portNum, _ := strconv.Atoi(port)
	transport := s.link.transport

	if err := transport.WritePacket(&packets.C2SIntention{
		ProtocolVersion: data.ProtocolVersion,
		ServerAddress:   ns.String(host),
		ServerPort:      ns.Uint16(portNum),
		Intent:          intent,
	}); err != nil {
		return err
	}
	transport.SetState(jp.StateLogin)

	ld := c.LoginData()
	return transport.WritePacket(&packets.C2SHello{
		Name:       ns.String(ld.Username),
		PlayerUUID: ld.UUID,
	})
}

// handleHandshake drives login -> configuration -> play and answers the
// connection-level packets (keep-alive, ping, transfer, disconnect) of state.
func (c *Client) handleHandshake(connCtx context.Context, state jp.State, pkt *jp.WirePacket) {
	switch state {
	case jp.StateLogin:
		if err := c.handleLogin(connCtx, pkt); err != nil {
			c.Logger.Println("login failed:", err)
			_ = c.Disconnect(false)
		}
	case jp.StateConfiguration:
		c.handleConfiguration(pkt)
	case jp.StatePlay:
		c.handlePlay(connCtx, pkt)
	}
}

func (c *Client) setState(state jp.State) {
	if t := c.transport(); t != nil {
		t.SetState(state)
	}
}

type loginOptions struct {
	keys      *crypto.SessionKeys
	threshold int
}

func (l *link) applyOptions(flags ns.Uint8, ack jp.Packet) error {
	var keys *crypto.SessionKeys
	var threshold *int
	if flags&packets.OptionEncryption != 0 {
		keys = l.login.keys
		if keys == nil {
			return errors.New("encryption requested before key exchange")
		}
	}
	if flags&packets.OptionCompression != 0 {
		threshold = &l.login.threshold
	}
	conn := l.transport.Conn()
	if conn == nil {
		return ErrNotConnected
	}
	if err := conn.ApplyOptions(ack, keys, threshold); err != nil {
		return err
	}
	if keys != nil {
		l.login.keys = nil
	}
	return nil
}

func (c *Client) handleLogin(ctx context.Context, pkt *jp.WirePacket) error {
	s := c.Session()
	if s == nil {
		return ErrNotConnected
	}
	switch pkt.PacketID {
	case packetids.S2CKeyID:
		if s.link.login.keys != nil || s.Conn() != nil && s.Conn().Encrypted() {
			return errors.New("duplicate login key exchange")
		}
		return c.handleKey(ctx, s.link, pkt)
	case packetids.S2CLoginDisconnectID:
		var d packets.S2CLoginDisconnectLogin
		if err := pkt.ReadInto(&d); err != nil {
			return err
		}
		c.Logger.Printf("login disconnect: %s", d.Reason)
		return c.Disconnect(false)
	case packetids.S2CSetupCompressionID:
		var d packets.S2CSetupCompression
		if err := pkt.ReadInto(&d); err != nil {
			return err
		}
		s.link.login.threshold = int(d.Threshold)
	case packetids.S2CApplyOptionsID:
		var d packets.S2CApplyOptions
		if err := pkt.ReadInto(&d); err != nil {
			return err
		}
		return s.link.applyOptions(d.Options, &packets.C2SOptionsApplied{})
	case packetids.S2CLoginFinishedID:
		var d packets.S2CLoginFinished
		if err := pkt.ReadInto(&d); err != nil {
			return err
		}
		if err := s.link.applyOptions(d.Options, &packets.C2SLoginAcknowledged{}); err != nil {
			return err
		}
		s.link.login = loginOptions{}
		c.setState(jp.StateConfiguration)
		c.Logger.Println("switched from login -> configuration state")
		return c.sendClientInformation()
	case packetids.S2CCustomQueryID:
		var d packets.S2CCustomQuery
		if err := pkt.ReadInto(&d); err != nil {
			return err
		}
		return c.WritePacket(&packets.C2SCustomQueryAnswer{MessageID: d.MessageID})
	case packetids.S2CCookieRequestLoginID:
		var d packets.S2CCookieRequestLogin
		if err := pkt.ReadInto(&d); err != nil {
			return err
		}
		return c.WritePacket(&packets.C2SCookieResponseLogin{Key: d.Key, Payload: s.link.cookie(d.Key)})
	}
	return nil
}

func (c *Client) handleKey(ctx context.Context, l *link, pkt *jp.WirePacket) error {
	var request packets.S2CKey
	if err := pkt.ReadInto(&request); err != nil {
		return err
	}
	exchange, err := crypto.NewKeyExchange()
	if err != nil {
		return err
	}
	c.sessionMu.RLock()
	sessionClient, ld := c.sessionClient, c.loginData
	c.sessionMu.RUnlock()
	keys, err := exchange.ClientKeys(request.ServerKey, crypto.LoginParams{
		ClientName:         ld.Username,
		ServerID:           string(request.ServerID),
		ProtocolVersion:    data.ProtocolVersion,
		Salt:               int64(request.Salt),
		ShouldAuthenticate: bool(request.ShouldAuthenticate),
	})
	if err != nil {
		return err
	}
	if request.ShouldAuthenticate {
		if sessionClient == nil {
			return errors.New("server requires online authentication")
		}
		if err := sessionClient.Join(ctx, ld.AccessToken, ld.UUID, keys.AuthenticationDigest); err != nil {
			return fmt.Errorf("session join: %w", err)
		}
	}
	l.login.keys = keys
	return l.transport.WritePacket(&packets.C2SKey{ClientKey: exchange.PublicKey, Signature: keys.Signature})
}

func (c *Client) handleConfiguration(pkt *jp.WirePacket) {
	switch pkt.PacketID {
	case packetids.S2CSelectKnownPacksID:
		_ = c.WritePacket(&packets.C2SSelectKnownPacks{})
	case packetids.S2CTransferConfigurationID:
		var d packets.S2CTransferConfiguration
		if c.Decode(pkt, &d) {
			c.transferTo(string(d.Host), int(d.Port), d.Properties)
		}
	case packetids.S2CStoreCookieConfigurationID:
		var d packets.S2CStoreCookieConfiguration
		if c.Decode(pkt, &d) {
			c.Session().link.storeCookie(d.Key, d.Payload)
		}
	case packetids.S2CCookieRequestConfigurationID:
		var d packets.S2CCookieRequestConfiguration
		if c.Decode(pkt, &d) {
			_ = c.WritePacket(&packets.C2SCookieResponseConfiguration{Key: d.Key, Payload: c.Session().link.cookie(d.Key)})
		}
	case packetids.S2CDisconnectConfigurationID:
		var d packets.S2CDisconnectConfiguration
		if err := pkt.ReadInto(&d); err != nil {
			c.Logger.Println("failed to parse disconnect configuration data:", err)
		}
		c.Logger.Printf("disconnected during configuration: %s", d.Reason)
		_ = c.Disconnect(false)
	case packetids.S2CFinishConfigurationID:
		_ = c.WritePacket(&packets.C2SFinishConfiguration{})
		c.setState(jp.StatePlay)
		c.Logger.Println("switched from configuration -> play state")
		time.Sleep(100 * time.Millisecond)
		// send chat session data if encryption was negotiated
		if conn := c.Conn(); conn != nil && conn.Encrypted() {
			if css, ok := c.Module("chat").(chatSessionSender); ok {
				_ = css.SendChatSessionData()
			}
		}
		c.firePlay()
	case packetids.S2CKeepAliveConfigurationID:
		var d packets.S2CKeepAliveConfiguration
		if c.Decode(pkt, &d) {
			_ = c.WritePacket(&packets.C2SKeepAliveConfiguration{KeepAliveID: d.KeepAliveID})
		}
	case packetids.S2CResourcePackPushConfigurationID:
		var d packets.S2CResourcePackPushConfiguration
		if c.Decode(pkt, &d) {
			_ = c.WritePacket(&packets.C2SResourcePackConfiguration{UUID: d.UUID, Result: 0})
		}
	case packetids.S2CPingConfigurationID:
		var d packets.S2CPingConfiguration
		if c.Decode(pkt, &d) {
			_ = c.WritePacket(&packets.C2SPongConfiguration{PingID: d.PingID})
		}
	case packetids.S2CCodeOfConductID:
		_ = c.WritePacket(&packets.C2SAcceptCodeOfConduct{})
	}
}

func (c *Client) handlePlay(connCtx context.Context, pkt *jp.WirePacket) {
	switch pkt.PacketID {
	case packetids.S2CTransferPlayID:
		var d packets.S2CTransferPlay
		if c.Decode(pkt, &d) {
			c.transferTo(string(d.Host), int(d.Port), d.Properties)
		}
	case packetids.S2CStoreCookiePlayID:
		var d packets.S2CStoreCookiePlay
		if c.Decode(pkt, &d) {
			c.Session().link.storeCookie(d.Key, d.Payload)
		}
	case packetids.S2CCookieRequestPlayID:
		var d packets.S2CCookieRequestPlay
		if c.Decode(pkt, &d) {
			_ = c.WritePacket(&packets.C2SCookieResponsePlay{Key: d.Key, Payload: c.Session().link.cookie(d.Key)})
		}
	case packetids.S2CDisconnectPlayID:
		var d packets.S2CDisconnectPlay
		if err := pkt.ReadInto(&d); err == nil {
			c.Logger.Printf("disconnect: %s", d.Reason)
		}
		_ = c.Disconnect(false)
	case packetids.S2CStartConfigurationID:
		if c.TreatTransferAsDisconnect {
			c.Logger.Println("server transfer detected, treating as disconnect")
			_ = c.Disconnect(false)
			return
		}

		c.Logger.Println("server transfer: play -> configuration")
		if s := c.Session(); s != nil {
			c.beginSession(connCtx, s.link)
		}
		c.fireTransfer()

		if err := c.WritePacket(&packets.C2SConfigurationAcknowledged{}); err != nil {
			c.Logger.Println("failed to send configuration_acknowledged:", err)
		}
		c.setState(jp.StateConfiguration)
	case packetids.S2CKeepAlivePlayID:
		var d packets.S2CKeepAlivePlay
		if c.Decode(pkt, &d) {
			_ = c.WritePacket(&packets.C2SKeepAlivePlay{KeepAliveID: d.KeepAliveID})
		}
	case packetids.S2CPingPlayID:
		var d packets.S2CPingPlay
		if c.Decode(pkt, &d) {
			_ = c.WritePacket(&packets.C2SPongPlay{PingID: d.PingID})
		}
	}
}

func (c *Client) sendClientInformation() error {
	w := ns.NewWriter()
	if err := w.WriteString(ns.String(cmp.Or(c.Brand, "vanilla"))); err != nil {
		return err
	}
	if err := c.WritePacket(&packets.C2SCustomPayloadConfiguration{
		Channel: "minecraft:brand", Data: w.Bytes(),
	}); err != nil {
		return err
	}
	// ModListPayload.createClient sends an empty map.
	if err := c.WritePacket(&packets.C2SCustomPayloadConfiguration{
		Channel: "minecraft:mod_list", Data: []byte{0},
	}); err != nil {
		return err
	}
	return c.WritePacket(&packets.C2SClientInformationConfiguration{
		Locale:              ns.String(c.Locale),
		ViewDistance:        ns.Int8(c.ViewDistance),
		ChatMode:            0,
		ChatColors:          true,
		DisplayedSkinParts:  0x7F,
		MainHand:            ns.VarInt(c.MainHand),
		EnableTextFiltering: false,
		AllowServerListings: true,
		ParticleStatus:      2,
	})
}
