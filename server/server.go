package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"syscall"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/metal-stack/go-dhcp-relay/config"
	"golang.org/x/net/ipv4"
)

type Server struct {
	config *config.Config
	log    *slog.Logger
	conn   *ipv4.PacketConn
}

func NewServer(log *slog.Logger, config *config.Config) (*Server, error) {
	var lc net.ListenConfig
	if config.VRF != "" {
		// bound to the vrf the socket receives on all interfaces of the vrf and the requests are routed to the servers with the routing table of the vrf
		lc.Control = func(network, address string, c syscall.RawConn) error {
			var bindErr error
			err := c.Control(func(fd uintptr) {
				bindErr = syscall.BindToDevice(int(fd), config.VRF)
			})
			if err != nil {
				return err
			}
			return bindErr
		}
	}

	conn, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf("%s:%d", net.IPv4zero, dhcpv4.ServerPort))
	if err != nil {
		return nil, err
	}
	packetConn := ipv4.NewPacketConn(conn)
	if err := packetConn.SetControlMessage(ipv4.FlagInterface, true); err != nil {
		return nil, err
	}

	s := &Server{
		config: config,
		log:    log,
		conn:   packetConn,
	}

	return s, nil
}

func (s *Server) Serve(ctx context.Context) {
	s.log.Info("starting dhcp relay", "listening interface", s.config.Interface, "dhcp helpers", s.config.DHCPServers, "vrf", s.config.VRF)

	defer func() {
		err := s.conn.Close()
		if err != nil {
			s.log.Error("error while closing connection", "error", err)
		}
	}()

	var (
		recvChan = make(chan []byte)
		errChan  = make(chan error)
		dropChan = make(chan bool)
	)

	for {
		go s.listen(recvChan, errChan, dropChan)

		select {
		case <-ctx.Done():
			s.log.Debug("shutdown signal received")
			return

		case recv := <-recvChan:
			packet, err := dhcpv4.FromBytes(recv)
			if err != nil {
				s.log.Error("failed to parse packet", "error", err)
				continue
			}

			err = s.handlePacket(packet)
			if err != nil {
				s.log.Error("failed to process packet", "error", err)
			}

		case err := <-errChan:
			s.log.Error("error listening for packets", "error", err)

		case <-dropChan:
			// noop
		}
	}
}

func (s *Server) listen(recvChan chan<- []byte, errChan chan<- error, dropChan chan<- bool) {
	bytes := make([]byte, 1024)

	n, cm, src, err := s.conn.ReadFrom(bytes)
	if err != nil {
		errChan <- fmt.Errorf("failed to read message:%w", err)
		return
	}
	if cm == nil {
		errChan <- fmt.Errorf("dropping packet due to missing control message, source address:%v", src)
		return
	}
	s.log.Debug("message received", "bytes read", n, "source address", src, "control message", cm)

	iface, err := net.InterfaceByIndex(cm.IfIndex)
	if err != nil {
		errChan <- fmt.Errorf("failed to retrieve interface %d:%w", cm.IfIndex, err)
		return
	}

	if cm.Dst.Equal(net.IPv4bcast) && iface.Name != s.config.Interface {
		s.log.Debug("dropping broadcast packet from unconfigured interface", "interface", iface.Name)
		dropChan <- true
		return
	}

	recvChan <- bytes
}
