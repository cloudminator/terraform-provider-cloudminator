package provider

import (
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// Acceptance tests create REAL resources. They run only with TF_ACC=1 and
// CLOUDMINATOR_ENDPOINT / CLOUDMINATOR_API_KEY / CLOUDMINATOR_ORG pointing at a
// disposable organization on a non-production platform — never a customer org.

func testAccPreCheck(t *testing.T) {
	t.Helper()
	for _, env := range []string{EnvEndpoint, EnvAPIKey, EnvOrg} {
		if os.Getenv(env) == "" {
			t.Fatalf("%s must be set for acceptance tests", env)
		}
	}
}

func TestAccDataSources(t *testing.T) {
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
data "cloudminator_regions" "all" {}
data "cloudminator_flavors" "all" {}
data "cloudminator_images" "all" {}
data "cloudminator_plans" "all" {}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttrSet("data.cloudminator_regions.all", "regions.#"),
				resource.TestCheckResourceAttrSet("data.cloudminator_flavors.all", "flavors.#"),
				resource.TestCheckResourceAttrSet("data.cloudminator_images.all", "images.#"),
				resource.TestCheckResourceAttrSet("data.cloudminator_plans.all", "plans.#"),
			),
		}},
	})
}

func TestAccBucket(t *testing.T) {
	name := fmt.Sprintf("tfacc-%d", time.Now().UnixNano())
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
resource "cloudminator_bucket" "b" {
  name = %q
  tags = { purpose = "tfacc" }
}
resource "cloudminator_bucket_key" "k" {
  bucket = cloudminator_bucket.b.id
}
`, name),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "id", name),
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "phase", "Running"),
					resource.TestCheckResourceAttrSet("cloudminator_bucket_key.k", "access_key_id"),
					resource.TestCheckResourceAttrSet("cloudminator_bucket_key.k", "secret_access_key"),
				),
			},
			{
				ResourceName:            "cloudminator_bucket.b",
				ImportState:             true,
				ImportStateIdFunc:       importID("cloudminator_bucket.b"),
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
		},
	})
}

func TestAccNetwork(t *testing.T) {
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
data "cloudminator_regions" "all" {}

locals {
  region           = [for r in data.cloudminator_regions.all.regions : r if r.capabilities.compute][0]
  can_disable_snat = local.region.capabilities.subnet_snat != false
}
resource "cloudminator_vpc" "v" {
  name   = "tfacc"
  region = local.region.id
}
resource "cloudminator_subnet" "s" {
  name   = "tfacc"
  vpc_id = cloudminator_vpc.v.id
  snat   = !local.can_disable_snat
  dhcp   = false
}
resource "cloudminator_vm" "fixed" {
  name      = "tfacc-fixed"
  image     = "debian-13"
  size      = "2c-4g"
  subnet_id = cloudminator_subnet.s.id
  fixed_ip  = cidrhost(cloudminator_subnet.s.cidr, 5)
}
resource "cloudminator_firewall" "https" {
  name      = "https"
  subnet_id = cloudminator_subnet.s.id
  protocol  = "tcp"
  port      = "443"
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttrSet("cloudminator_vpc.v", "cidr"),
				resource.TestCheckResourceAttr("cloudminator_subnet.s", "dhcp", "false"),
			),
		}},
	})
}

func TestAccSecret(t *testing.T) {
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
data "cloudminator_regions" "all" {}

resource "cloudminator_secret" "s" {
  name   = "tfacc"
  region = [for r in data.cloudminator_regions.all.regions : r.id if r.capabilities.secrets][0]
  data   = { password = "not-a-real-secret" }
}
`,
			Check: resource.TestCheckResourceAttrSet("cloudminator_secret.s", "path"),
		}},
	})
}

// TestAccVM boots a small VM with a fixed address, then renames it, grows its disk
// and stops it in place, and imports it. It takes a few minutes on a real platform.
func TestAccVM(t *testing.T) {
	cfg := func(name string, disk int, running bool) string {
		return fmt.Sprintf(`
data "cloudminator_regions" "all" {}

resource "cloudminator_vpc" "v" {
  name   = "tfacc-vm"
  region = [for r in data.cloudminator_regions.all.regions : r.id if r.capabilities.compute][0]
}
resource "cloudminator_subnet" "s" {
  name   = "tfacc-vm"
  vpc_id = cloudminator_vpc.v.id
}
resource "cloudminator_vm" "vm" {
  name      = %q
  image     = "debian-13"
  size      = "2c-4g"
  disk_gb   = %d
  running   = %t
  subnet_id = cloudminator_subnet.s.id
  fixed_ip  = cidrhost(cloudminator_subnet.s.cidr, 5)
  tags      = { purpose = "tfacc" }
}
`, name, disk, running)
	}
	const vm = "cloudminator_vm.vm"
	var id string
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("tfacc", 20, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(vm, "phase", "Running"),
					resource.TestCheckResourceAttrSet(vm, "private_ip"),
					resource.TestMatchResourceAttr(vm, "fixed_ip", regexp.MustCompile(`^[0-9.]+\.5$`)),
					resource.TestCheckResourceAttrWith(vm, "id", func(v string) error { id = v; return nil }),
				),
			},
			{
				Config: cfg("tfacc-renamed", 30, false),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(vm, "name", "tfacc-renamed"),
					resource.TestCheckResourceAttr(vm, "disk_gb", "30"),
					resource.TestCheckResourceAttr(vm, "phase", "Stopped"),
					resource.TestCheckResourceAttrWith(vm, "id", func(v string) error {
						if v != id {
							return fmt.Errorf("the VM was replaced: id %s, was %s", v, id)
						}
						return nil
					}),
				),
			},
			{
				ResourceName:            vm,
				ImportState:             true,
				ImportStateIdFunc:       importID(vm),
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
		},
	})
}

// Leaves the project's default network behind.
func TestAccVMDefaultNetwork(t *testing.T) {
	cfg := func(tag string) string {
		return fmt.Sprintf(`
resource "cloudminator_vm" "v" {
  name  = "tfacc-default-network"
  image = "debian-13"
  size  = "2c-4g"
  tags  = { purpose = %q }
}
`, tag)
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("one"), Check: resource.TestCheckResourceAttrSet("cloudminator_vm.v", "subnet_id")},
			{Config: cfg("two"), Check: resource.TestCheckResourceAttrSet("cloudminator_vm.v", "subnet_id")},
			{
				ResourceName:            "cloudminator_vm.v",
				ImportState:             true,
				ImportStateIdFunc:       importID("cloudminator_vm.v"),
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
		},
	})
}
