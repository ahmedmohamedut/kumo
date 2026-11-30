package instance_test

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/ahmedmohamedut/kumo/internal/service"
	"github.com/ahmedmohamedut/kumo/internal/service/instance"
	"github.com/ahmedmohamedut/kumo/internal/service/task"
)

// The allocator hands out addresses in rotation (04-libvirt-integration.md
// section 6.4): the first free address after the one the subnet handed out
// last, wrapping round to the lowest.
func TestAllocateIPRotates(t *testing.T) {
	t.Parallel()

	// 10.9.0.0/29 inside a VPC whose gateway is 10.9.0.1: the usable
	// addresses are .2 to .6 (.0 is the network, .7 the broadcast).
	gateway := netip.MustParseAddr("10.9.0.1")
	tests := []struct {
		name      string
		allocated []string
		last      string
		want      string
	}{
		{name: "a fresh subnet starts at the lowest", want: "10.9.0.2"},
		{name: "the next after the cursor", allocated: []string{"10.9.0.2"}, last: "10.9.0.2", want: "10.9.0.3"},
		{
			name: "a released address below the cursor is skipped",
			// .2 was released; the lowest-free rule would hand it straight back.
			allocated: []string{"10.9.0.3"}, last: "10.9.0.3", want: "10.9.0.4",
		},
		{name: "taken addresses after the cursor are skipped", allocated: []string{"10.9.0.3", "10.9.0.4"}, last: "10.9.0.2", want: "10.9.0.5"},
		{name: "past the last usable it wraps to the lowest free", allocated: []string{"10.9.0.6"}, last: "10.9.0.6", want: "10.9.0.2"},
		{name: "the wrap skips taken addresses", allocated: []string{"10.9.0.2", "10.9.0.6"}, last: "10.9.0.6", want: "10.9.0.3"},
		{name: "the only free address is the cursor's own", allocated: []string{"10.9.0.2", "10.9.0.3", "10.9.0.4", "10.9.0.6"}, last: "10.9.0.5", want: "10.9.0.5"},
		{name: "a cursor outside the subnet starts at the lowest", last: "10.8.0.4", want: "10.9.0.2"},
		{name: "an unreadable cursor starts at the lowest", last: "not-an-address", want: "10.9.0.2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := instance.AllocateIP("10.9.0.0/29", gateway, tt.allocated, tt.last)
			if err != nil {
				t.Fatalf("AllocateIP(): %v", err)
			}
			if got.String() != tt.want {
				t.Errorf("AllocateIP() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestAllocateIPRefusesAFullSubnet(t *testing.T) {
	t.Parallel()

	full := []string{"10.9.0.2", "10.9.0.3", "10.9.0.4", "10.9.0.5", "10.9.0.6"}
	_, err := instance.AllocateIP("10.9.0.0/29", netip.MustParseAddr("10.9.0.1"), full, "10.9.0.4")
	if !errors.Is(err, service.ErrQuota) {
		t.Fatalf("AllocateIP() on a full subnet = %v, want ErrQuota", err)
	}
	if _, err := instance.AllocateIP("not-a-cidr", netip.MustParseAddr("10.9.0.1"), nil, ""); err == nil {
		t.Fatal("AllocateIP() with an unreadable CIDR succeeded")
	}
}

// The failure the rotation fixes: an instance terminated and a new one
// launched right after must not be handed the address just released, because
// dnsmasq still holds that address's lease for the old MAC and would give the
// new guest nothing.
func TestLaunchDoesNotReuseAnAddressJustReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	first := h.runningInstance(t, "first")
	second := h.runningInstance(t, "second")
	released := ipOf(t, first)

	queued, err := h.svc.Terminate(t.Context(), first.ID)
	if err != nil {
		t.Fatalf("Terminate(): %v", err)
	}
	if err := h.runTask(t, queued, task.TypeInstanceTerminate); err != nil {
		t.Fatalf("TerminateHandler(): %v", err)
	}

	third := h.runningInstance(t, "third")
	got := ipOf(t, third)
	if got == released {
		t.Fatalf("the new instance was handed %s, the address the terminated one just released", got)
	}
	if got.Compare(ipOf(t, second)) <= 0 {
		t.Errorf("the new instance got %s, want the next address after the last one handed out (%s)", got, ipOf(t, second))
	}
}

func ipOf(t *testing.T, i instance.Instance) netip.Addr {
	t.Helper()
	if i.PrivateIP == nil {
		t.Fatalf("instance %s has no address", i.ID)
	}
	addr, err := netip.ParseAddr(*i.PrivateIP)
	if err != nil {
		t.Fatalf("instance %s address %q: %v", i.ID, *i.PrivateIP, err)
	}
	return addr
}
