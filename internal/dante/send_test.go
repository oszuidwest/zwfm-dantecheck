package dante

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var testDevice = netip.MustParseAddr("192.0.2.1")

// readOnly repeats the list on purpose. Whoever adds an opcode must do it here too.
var readOnly = map[operation]bool{
	{0x2809, 0x1000}: true, {0x2809, 0x3400}: true, {0x2809, 0x3600}: true,
	{0x280F, 0x1000}: true, {0x280F, 0x3400}: true, {0x280F, 0x3600}: true,
}

func TestOnlyListedOpcodesPass(t *testing.T) {
	t.Parallel()
	if !maps.Equal(allowed, readOnly) {
		t.Error("the list in send.go is not the one in this test")
	}
	refused := func(protocol, opcode int) {
		op := operation{uint16(protocol), uint16(opcode)}
		if err := verify(testDevice, request(op.protocol, op.opcode, 1)); errors.Is(err, errRefused) == readOnly[op] {
			t.Fatalf("%04x/%04x: %v", protocol, opcode, err)
		}
	}
	for opcode := range 1 << 16 {
		for _, protocol := range []int{0x2729, 0x27FF, 0x2801, 0x2809, 0x280C, 0x280F, 0x1200, 0xFFFF} {
			refused(protocol, opcode)
		}
	}
	for protocol := range 1 << 16 {
		for _, opcode := range []int{0x1000, 0x3400, 0x3600} {
			refused(protocol, opcode)
		}
	}
}

func TestVerifyRefusesOddPackets(t *testing.T) {
	t.Parallel()
	read, ask := request(protocol2809, opChannelCount, 1), question()
	changed := func(packet []byte, at int, value byte) []byte {
		b := slices.Clone(packet)
		b[at] = value
		return b
	}
	for name, c := range map[string]struct {
		to     netip.Addr
		packet []byte
		ok     bool
	}{
		"read request":              {testDevice, read, true},
		"mDNS question":             {mdnsGroup, ask, true},
		"empty":                     {testDevice, nil, false},
		"cut off":                   {testDevice, read[:9], false},
		"wrong length":              {testDevice, append(slices.Clone(read), 0), false},
		"answer":                    {testDevice, changed(read, 9, 1), false},
		"to multicast":              {netip.MustParseAddr("224.0.0.231"), read, false},
		"to broadcast":              {netip.MustParseAddr("255.255.255.255"), read, false},
		"to the mDNS group":         {mdnsGroup, read, false},
		"to nowhere":                {netip.Addr{}, read, false},
		"to 0.0.0.0":                {netip.IPv4Unspecified(), read, false},
		"mDNS answer":               {mdnsGroup, changed(ask, 2, 0x84), false},
		"other mDNS question":       {mdnsGroup, changed(ask, 20, 'x'), false},
		"mDNS question to a device": {testDevice, ask, false},
	} {
		if err := verify(c.to, c.packet); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSendKeepsRefusedPacketsInside(t *testing.T) {
	t.Parallel()
	from, to := listen(t), listen(t)
	addr := to.LocalAddr().(interface{ AddrPort() netip.AddrPort }).AddrPort()
	if err := send(from, addr, request(protocol2809, 0x1001, 1)); !errors.Is(err, errRefused) { // rename the device
		t.Fatal(err)
	}
	if err := send(from, addr, request(protocol2809, opChannelCount, 2)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 100)
	if n, err := to.Read(buf); err != nil || !slices.Equal(buf[:n], request(protocol2809, opChannelCount, 2)) {
		t.Errorf("the first packet to arrive is %x, %v", buf[:n], err)
	}
}

// There must be no second way to the Dante network. This looks in all code for other ways to
// open a UDP connection or to send a datagram.
func TestSendIsTheOnlyWayOut(t *testing.T) {
	t.Parallel()
	forbidden := []string{
		"WriteTo", "WriteToUDP", "WriteToUDPAddrPort", "WriteMsgUDP", "WriteMsgUDPAddrPort", "WriteBatch",
		"Dial", "DialTimeout", "DialContext", "DialUDP", "DialIP", "ListenIP", "ListenUDP", "ListenMulticastUDP",
		"Sendto", "SendTo", "WSASendto", "WSASendTo", "Sendmsg", "WSASendMsg",
	}
	root := filepath.Join("..", "..")
	files, writes := 0, 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "simulate" {
			return filepath.SkipDir // only for tests, see below
		}
		if d.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		files++
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		for _, i := range file.Imports {
			if strings.HasSuffix(i.Path.Value, `/simulate"`) {
				t.Errorf("%s uses the simulation", path)
			}
		}
		ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				in, _ := stack[1].(*ast.FuncDecl) // stack[0] is the file
				if n.Sel.Name == "WriteToUDPAddrPort" && in != nil && in.Name.Name == "send" && filepath.Base(path) == "send.go" {
					writes++
				} else if slices.Contains(forbidden, n.Sel.Name) {
					t.Errorf("%s uses %s", path, n.Sel.Name)
				}
			case *ast.BasicLit:
				if text, _ := strconv.Unquote(n.Value); strings.HasPrefix(text, "udp") && filepath.Base(path) != "network.go" {
					t.Errorf("%s opens %s", path, n.Value)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if writes != 1 || files < 10 {
		t.Errorf("found %d writes in %d files", writes, files)
	}
}
