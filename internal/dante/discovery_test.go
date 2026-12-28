package dante

import (
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

func answer(t *testing.T, name string, bodies ...dnsmessage.ResourceBody) []byte {
	t.Helper()
	m := dnsmessage.Message{Header: dnsmessage.Header{Response: true}}
	for i, body := range bodies {
		r := dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: 4500}, Body: body}
		if i == 0 {
			m.Answers = append(m.Answers, r)
		} else {
			m.Additionals = append(m.Additionals, r)
		}
	}
	b, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAnnounce(t *testing.T) {
	t.Parallel()
	n := testNetwork()
	host := dnsmessage.MustNewName("Studio Pc.local.")
	arc := answer(t, "Studio Pc."+serviceARC, &dnsmessage.SRVResource{Port: 4440, Target: host}, &dnsmessage.TXTResource{TXT: []string{"arcp_vers=2.8.9", "loose"}})
	n.announce(arc[:len(arc)-1]) // cut off
	if len(n.announced) != 0 {
		t.Errorf("%v", n.announced)
	}
	n.announce(arc)
	n.announce(answer(t, "studio pc."+serviceCMC, &dnsmessage.SRVResource{Port: 8800, Target: host}, &dnsmessage.TXTResource{TXT: []string{"id=020000FFFE000001"}}))
	n.announce(answer(t, "Studio Pc._http._tcp.local.", &dnsmessage.SRVResource{Port: 80, Target: host}))
	want := announcement{name: "Studio Pc", id: "020000fffe000001", port: 4440, version: "2.8.9"}
	if a := n.announced["studio pc"]; len(n.announced) != 1 || *a != want {
		t.Errorf("%+v", a)
	}
	n.announce(answer(t, "New name."+serviceCMC, &dnsmessage.TXTResource{TXT: []string{"id=020000fffe000001"}}))
	if a := n.announced["new name"]; len(n.announced) != 1 || a == nil {
		t.Errorf("the old name is still there: %v", n.announced)
	}
}

func TestQuestion(t *testing.T) {
	t.Parallel()
	var m dnsmessage.Message
	err := m.Unpack(question())
	want := []dnsmessage.Question{
		{Name: dnsmessage.MustNewName("_netaudio-arc._udp.local."), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET},
		{Name: dnsmessage.MustNewName("_netaudio-cmc._udp.local."), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET},
	}
	if err != nil || m.Response || !slices.Equal(m.Questions, want) {
		t.Errorf("%+v, %v", m, err)
	}
}
