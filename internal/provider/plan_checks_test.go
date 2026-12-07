package provider

import (
	"fmt"
	"net/netip"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// refused is a step whose plan fails; unchanged is one that proves nothing happened to
// what cfg describes.
func refused(cfg, want string) resource.TestStep {
	return resource.TestStep{Config: cfg, PlanOnly: true, ExpectError: regexp.MustCompile(want)}
}

func unchanged(cfg string) resource.TestStep {
	return resource.TestStep{Config: cfg, ConfigPlanChecks: resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
	}}
}

// A change that replaces the VM, but whose create the API would refuse, fails in the plan.
func TestVMReplacementRefusedInPlan(t *testing.T) {
	srv := newFakePlatform(t, withCatalog)
	const onSubnet = "subnet_id = cloudminator_subnet.app.id\n"
	cfg := func(subnetArgs, vmArgs string) string {
		return providerBlock(srv.URL) + network(subnetArgs) + vm(vmArgs)
	}
	image := func(id, args string) string {
		return regexp.MustCompile(`debian-13`).ReplaceAllString(cfg("", args), id)
	}
	start := cfg("", onSubnet+`fixed_ip = "10.0.0.5"`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{Config: start},
			refused(cfg("", onSubnet+`fixed_ip = "10.0.9.5"`), `outside the\s+subnet`),
			refused(cfg("", onSubnet+`fixed_ip = "10.0.0.1"`), `subnet's\s+gateway`),
			refused(cfg("", onSubnet+`fixed_ip = "10.0.0.255"`), `broadcast`),
			refused(cfg("", onSubnet+`fixed_ip = "10.0.0.10"`), `DHCP pool`),
			refused(cfg("", onSubnet+`region = "eu-north-1"`), `Region differs from the subnet's`),
			refused(cfg("", onSubnet+"zone = \"eu-north-1a\"\nfixed_ip = \"10.0.0.5\""), `Unknown zone`),
			refused(cfg("", `region = "eu-nowhere-1"`), `Unknown region`),
			refused(cfg("", `region = "EU-Central-1"`), `Unknown region`),
			refused(cfg("", `subnet_id = "subnet-gone"`), `Subnet not found`),
			refused(image("debian-1", onSubnet), `Image not available`),
			unchanged(start),
		},
	})
}

func TestVMOnSubnetWithoutDHCP(t *testing.T) {
	srv := newFakePlatform(t, withCatalog)
	const onSubnet = "subnet_id = cloudminator_subnet.app.id\n"
	cfg := func(dhcp bool, vmArgs string) string {
		return providerBlock(srv.URL) + network(fmt.Sprintf("dhcp = %t", dhcp)) + vm(vmArgs)
	}
	start := cfg(false, onSubnet+`fixed_ip = "10.0.0.20"`)
	replaced := regexp.MustCompile(`debian-13`).ReplaceAllString(cfg(false, onSubnet), "debian-12")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{Config: start},
			refused(replaced, `Subnet without DHCP needs a fixed_ip`),
			unchanged(start),
			{
				// The same plan turns DHCP on first, so the replacement is fine.
				Config:           regexp.MustCompile(`debian-13`).ReplaceAllString(cfg(true, onSubnet), "debian-12"),
				ConfigPlanChecks: expectVM(plancheck.ResourceActionDestroyBeforeCreate),
			},
		},
	})
}

func TestSubnetRefusedInPlan(t *testing.T) {
	srv := newFakePlatform(t, withCatalog)
	cfg := func(region, args string) string {
		return regexp.MustCompile(`eu-central-1`).ReplaceAllString(providerBlock(srv.URL)+network(args), region)
	}
	central := func(args string) string { return cfg("eu-central-1", args) }
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			// On a first create, with the VPC not there yet.
			refused(central(`cidr = "10.0.0.0/29"`), `Subnet too small for DHCP`),
			refused(central("cidr = \"10.0.0.0/31\"\ndhcp = false"), `Subnet too small`),
			refused(central(`cidr = "10.0.0.5/24"`), `The range\s+is\s+10.0.0.0/24`),
			refused(central(`cidr = "fd00::/64"`), `Invalid range`),
			refused(central("cidr = \"10.0.0.0/24\"\ngateway = \"10.0.1.1\""), `Unusable gateway`),
			refused(central("cidr = \"10.0.0.0/24\"\ngateway = \"10.0.0.100\""), `DHCP pool`),
			refused(cfg("eu-nowhere-1", ""), `Unknown region`),
			// On a replacement.
			{Config: central("cidr = \"10.0.0.0/29\"\ndhcp = false")},
			refused(central("cidr = \"10.0.0.0/29\"\ndhcp = true"), `Subnet too small for DHCP`),
			refused(central(`cidr = "10.9.0.0/24"`), `Range outside the VPC`),
			unchanged(central("cidr = \"10.0.0.0/29\"\ndhcp = false")),
			// SNAT can be turned off here.
			{Config: central("cidr = \"10.0.0.0/29\"\ndhcp = false\nsnat = false")},
			{Config: cfg("eu-north-1", `cidr = "10.0.0.0/24"`)},
			refused(cfg("eu-north-1", "cidr = \"10.0.0.0/24\"\nsnat = false"), `SNAT can't be turned off here`),
			refused(cfg("eu-north-1", "cidr = \"10.0.1.0/24\"\nsnat = false"), `SNAT can't be turned off here`),
		},
	})
}

func TestDHCPPool(t *testing.T) {
	for cidr, want := range map[string]string{
		"10.0.0.0/24":   "10.0.0.10-10.0.0.250",
		"10.0.0.0/22":   "10.0.0.10-10.0.3.250",
		"10.0.0.128/25": "10.0.0.138-10.0.0.250",
		"10.0.0.32/27":  "10.0.0.42-10.0.0.58",
		"10.0.0.16/28":  "10.0.0.20-10.0.0.28",
		"10.0.0.0/29":   "",
	} {
		got := ""
		if lo, hi, ok := dhcpPool(netip.MustParsePrefix(cidr)); ok {
			got = lo.String() + "-" + hi.String()
		}
		if got != want {
			t.Errorf("dhcpPool(%s) = %q, want %q", cidr, got, want)
		}
	}
}
