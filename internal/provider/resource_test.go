package provider

import (
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/cloudminator/terraform-provider-cloudminator/internal/client"
)

var testProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"cloudminator": providerserver.NewProtocol6WithError(New("test")()),
}

func providerBlock(endpoint string) string {
	return fmt.Sprintf(`
provider "cloudminator" {
  endpoint = %q
  api_key  = "cm_test"
  org      = "acme"
  project  = "prod"
}
`, endpoint)
}

func init() { client.PollInterval = 10 * time.Millisecond }

// These run the real Terraform CLI against an in-memory fake platform, so they
// need a terraform (or tofu via TF_ACC_TERRAFORM_PATH) binary but no credentials.

func TestBucketLifecycle(t *testing.T) {
	srv := newFakePlatform(t)
	cfg := func(quota int, env string) string {
		return providerBlock(srv.URL) + fmt.Sprintf(`
resource "cloudminator_bucket" "b" {
  name        = "backups"
  quota_bytes = %d
  tags        = { env = %q }
}
`, quota, env)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(1000, "prod"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "id", "backups"),
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "org", "acme"),
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "project", "prod"),
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "region", "eu-central-1"),
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "phase", "Running"),
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "s3_name", "backups"),
				),
			},
			{
				// quota and tags change in place via :update.
				Config: cfg(2000, "staging"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("cloudminator_bucket.b", plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "quota_bytes", "2000"),
					resource.TestCheckResourceAttr("cloudminator_bucket.b", "tags.env", "staging"),
				),
			},
			{
				ResourceName:            "cloudminator_bucket.b",
				ImportState:             true,
				ImportStateId:           "acme/prod/backups",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
			{
				// Changing the region replaces the bucket.
				Config: providerBlock(srv.URL) + `
resource "cloudminator_bucket" "b" {
  name        = "backups"
  region      = "eu-north-1"
  quota_bytes = 2000
  tags        = { env = "staging" }
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("cloudminator_bucket.b", plancheck.ResourceActionDestroyBeforeCreate)},
				},
			},
		},
	})
}

func TestVMLifecycle(t *testing.T) {
	srv := newFakePlatform(t)
	cfg := func(name, size string, disk int, running bool) string {
		return providerBlock(srv.URL) + network("") + fmt.Sprintf(`
resource "cloudminator_vm" "web" {
  name      = %q
  image     = "debian-13"
  size      = %q
  disk_gb   = %d
  running   = %t
  subnet_id = cloudminator_subnet.app.id
  fixed_ip  = "10.0.0.7"
}
`, name, size, disk, running)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("web", "2c-4g", 20, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestMatchResourceAttr("cloudminator_vm.web", "id", regexp.MustCompile(`^vm-[0-9a-f]{24}$`)),
					resource.TestCheckResourceAttr("cloudminator_vm.web", "phase", "Running"),
					resource.TestCheckResourceAttr("cloudminator_vm.web", "private_ip", "10.0.0.7"),
					// The API stores "10.0.0.7/24"; state keeps the bare address.
					resource.TestCheckResourceAttr("cloudminator_vm.web", "fixed_ip", "10.0.0.7"),
				),
			},
			{
				// Rename, resize, grow the disk and power off: all in place.
				Config: cfg("web-1", "4c-8g", 40, false),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("cloudminator_vm.web", plancheck.ResourceActionUpdate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("cloudminator_vm.web", "name", "web-1"),
					resource.TestCheckResourceAttr("cloudminator_vm.web", "size", "4c-8g"),
					resource.TestCheckResourceAttr("cloudminator_vm.web", "disk_gb", "40"),
					resource.TestCheckResourceAttr("cloudminator_vm.web", "running", "false"),
					resource.TestCheckResourceAttr("cloudminator_vm.web", "phase", "Stopped"),
				),
			},
			{
				// Shrinking the disk replaces the VM.
				Config: cfg("web-1", "4c-8g", 30, false),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("cloudminator_vm.web", plancheck.ResourceActionDestroyBeforeCreate)},
				},
			},
			{
				ResourceName:            "cloudminator_vm.web",
				ImportState:             true,
				ImportStateIdFunc:       importID("cloudminator_vm.web"),
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
		},
	})
}

// network is a VPC with one subnet, "app".
func network(subnetArgs string) string {
	return `
resource "cloudminator_vpc" "main" {
  name   = "main"
  region = "eu-central-1"
}
resource "cloudminator_subnet" "app" {
  name   = "app"
  vpc_id = cloudminator_vpc.main.id
` + subnetArgs + `
}
`
}

// vm is the VM "web" with extra arguments.
func vm(args string) string {
	return `
resource "cloudminator_vm" "web" {
  name  = "web"
  image = "debian-13"
  size  = "2c-4g"
` + args + `
}
`
}

func expectVM(a plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("cloudminator_vm.web", a)}}
}

func TestVMDefaultNetwork(t *testing.T) {
	srv := newFakePlatform(t)
	cfg := func(args string) string { return providerBlock(srv.URL) + vm(args) }
	// The fake numbers what it creates: the default VPC, its subnet, the VM.
	const subnet, id = "subnet-000000000000000000000002", "vm-000000000000000000000003"
	const tags = `tags = { role = "web" }`
	check := resource.ComposeAggregateTestCheckFunc(
		resource.TestCheckResourceAttr("cloudminator_vm.web", "subnet_id", subnet),
		resource.TestCheckResourceAttr("cloudminator_vm.web", "id", id),
	)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				// Every step also checks that a following plan is empty.
				Config: cfg(""),
				Check:  check,
			},
			{
				Config:           cfg(tags),
				ConfigPlanChecks: expectVM(plancheck.ResourceActionUpdate),
				Check:            check,
			},
			{
				ResourceName:            "cloudminator_vm.web",
				ImportState:             true,
				ImportStateIdFunc:       importID("cloudminator_vm.web"),
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
			{
				// Writing down the subnet the VM is on changes nothing, nor does removing it.
				Config:           cfg(tags + "\nsubnet_id = \"" + subnet + "\""),
				ConfigPlanChecks: expectVM(plancheck.ResourceActionNoop),
				Check:            check,
			},
			{
				Config:           cfg(tags),
				ConfigPlanChecks: expectVM(plancheck.ResourceActionNoop),
				Check:            check,
			},
			{
				// A replacement in another region goes on that region's default network.
				Config:           cfg(tags + "\nregion = \"eu-north-1\""),
				ConfigPlanChecks: expectVM(plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckResourceAttr("cloudminator_vm.web", "subnet_id", "subnet-000000000000000000000005"),
			},
			{
				Config:           cfg(tags+"\nsubnet_id = cloudminator_subnet.app.id") + network(""),
				ConfigPlanChecks: expectVM(plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckResourceAttrPair("cloudminator_vm.web", "subnet_id", "cloudminator_subnet.app", "id"),
			},
		},
	})
}

// An API that leaves the VM without a subnet.
func TestVMWithoutDefaultNetwork(t *testing.T) {
	srv := newFakePlatform(t, func(f *fakePlatform) { f.noDefaultNetwork = true })
	none := resource.TestCheckNoResourceAttr("cloudminator_vm.web", "subnet_id")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{Config: providerBlock(srv.URL) + vm(""), Check: none},
			{
				Config:           providerBlock(srv.URL) + vm(`tags = { role = "web" }`),
				ConfigPlanChecks: expectVM(plancheck.ResourceActionUpdate),
				Check:            none,
			},
		},
	})
}

func TestVMConfigValidation(t *testing.T) {
	srv := newFakePlatform(t)
	step := func(args, want string) resource.TestStep {
		return resource.TestStep{Config: providerBlock(srv.URL) + vm(args), PlanOnly: true, ExpectError: regexp.MustCompile(want)}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			step(`fixed_ip = "10.0.0.7"`, `fixed_ip needs subnet_id`),
			step(`subnet_id = ""`, `Empty subnet_id`),
			step("subnet_id = \"subnet-1\"\nfixed_ip = \"10.0.0.7/24\"", `Invalid fixed_ip`),
		},
	})
}

func TestRegionCapabilities(t *testing.T) {
	cfg := func(url string) string { return providerBlock(url) + `data "cloudminator_regions" "all" {}` }
	old := func(f *fakePlatform) {
		f.regions = []map[string]any{{"id": "eu-central-1", "capabilities": map[string]any{"compute": true}}}
	}
	const snat = "regions.%d.capabilities.subnet_snat"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg(newFakePlatform(t, withCatalog).URL),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.cloudminator_regions.all", fmt.Sprintf(snat, 0), "true"),
					resource.TestCheckResourceAttr("data.cloudminator_regions.all", fmt.Sprintf(snat, 1), "false"),
				),
			},
			{
				Config: cfg(newFakePlatform(t, old).URL),
				Check:  resource.TestCheckNoResourceAttr("data.cloudminator_regions.all", fmt.Sprintf(snat, 0)),
			},
		},
	})
}

func TestSecretLifecycle(t *testing.T) {
	srv := newFakePlatform(t)
	cfg := func(region, password string) string {
		return providerBlock(srv.URL) + fmt.Sprintf(`
resource "cloudminator_secret" "db" {
  name   = "db"
  %s
  data   = { password = %q }
}
`, region, password)
	}
	expect := func(a plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("cloudminator_secret.db", a)}}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				// The region is required and has no default.
				Config:      cfg("", "one"),
				ExpectError: regexp.MustCompile(`argument "region" is required`),
			},
			{
				Config: cfg(`region = "eu-central-1"`, "one"),
				Check:  resource.TestCheckResourceAttr("cloudminator_secret.db", "region", "eu-central-1"),
			},
			{
				Config:           cfg(`region = "eu-central-1"`, "two"),
				ConfigPlanChecks: expect(plancheck.ResourceActionUpdate),
			},
			{
				Config:           cfg(`region = "eu-north-1"`, "two"),
				ConfigPlanChecks: expect(plancheck.ResourceActionDestroyBeforeCreate),
			},
		},
	})
}

func importID(name string) resource.ImportStateIdFunc {
	return func(s *terraform.State) (string, error) {
		rs, ok := s.RootModule().Resources[name]
		if !ok {
			return "", fmt.Errorf("%s not in state", name)
		}
		a := rs.Primary.Attributes
		return a["org"] + "/" + a["project"] + "/" + a["id"], nil
	}
}
