package provider

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/cloudminator/terraform-provider-cloudminator/internal/client"
)

// Plan-time checks for VMs and networks. They refuse what the API would refuse, because a
// replacement destroys the old resource before the API sees the new one. Terraform plans a
// replacement first as a change and then as a create, so a check on creates (no prior
// state) covers replacements too.
//
// A check is skipped when it depends on a value that is not known yet, or on something the
// API key may not read. The API then decides at apply.

// lookups is what the checks have read, or planned, in this run.
type lookups struct {
	mu      sync.Mutex
	regions []client.Region
	images  map[string][]client.Image // by region
	// dhcp is the planned DHCP setting of each existing subnet in the plan. The API still
	// reports the present one while its VMs are planned.
	dhcp map[string]bool
}

func (d *providerData) regionCatalog(ctx context.Context) []client.Region {
	d.lookups.mu.Lock()
	defer d.lookups.mu.Unlock()
	if d.lookups.regions == nil {
		d.lookups.regions, _ = d.client.ListRegions(ctx)
	}
	return d.lookups.regions
}

func (d *providerData) imageCatalog(ctx context.Context, region string) []client.Image {
	d.lookups.mu.Lock()
	defer d.lookups.mu.Unlock()
	if _, ok := d.lookups.images[region]; !ok {
		list, err := d.client.ListImages(ctx, region)
		if err != nil {
			return nil
		}
		if d.lookups.images == nil {
			d.lookups.images = map[string][]client.Image{}
		}
		d.lookups.images[region] = list.Images
	}
	return d.lookups.images[region]
}

func (d *providerData) planDHCP(subnetID string, on bool) {
	d.lookups.mu.Lock()
	defer d.lookups.mu.Unlock()
	if d.lookups.dhcp == nil {
		d.lookups.dhcp = map[string]bool{}
	}
	d.lookups.dhcp[subnetID] = on
}

// subnetDHCP is the subnet's DHCP setting once this plan is applied.
func (d *providerData) subnetDHCP(subnet client.Envelope[client.SubnetSpec]) bool {
	d.lookups.mu.Lock()
	defer d.lookups.mu.Unlock()
	if on, ok := d.lookups.dhcp[subnet.Metadata.ID]; ok {
		return on
	}
	return subnet.Spec.DHCP
}

func known(v types.String) bool { return !v.IsNull() && !v.IsUnknown() }

// planScope returns the org and project a planned resource goes in; ok is false while
// they are not known.
func (b *base) planScope(cfgOrg, cfgProject, org, project types.String) (o, p string, ok bool) {
	if cfgOrg.IsUnknown() || cfgProject.IsUnknown() {
		return "", "", false
	}
	var missing diag.Diagnostics // reported at apply
	o = b.resolveOrg(org, &missing)
	return o, b.resolveProject(project), o != ""
}

// checkRegion refuses a region that is not in the catalog, or is written differently there:
// the API would return its own spelling, which Terraform rejects after the create.
func (d *providerData) checkRegion(ctx context.Context, v types.String, diags *diag.Diagnostics) {
	if !known(v) {
		return
	}
	var ids []string
	for _, r := range d.regionCatalog(ctx) {
		if r.ID == v.ValueString() {
			return
		}
		ids = append(ids, r.ID)
	}
	if len(ids) > 0 {
		diags.AddAttributeError(path.Root("region"), "Unknown region",
			fmt.Sprintf("There is no region %q. Use one of: %s.", v.ValueString(), strings.Join(ids, ", ")))
	}
}

// readForPlan reads a resource that a planned one refers to. It adds an error when that does
// not exist or can't be used, and returns ok=false when there is nothing to check against.
func readForPlan[S any](ctx context.Context, d *providerData, org, project, kind, label string, id types.String, attr path.Path, diags *diag.Diagnostics) (env client.Envelope[S], ok bool) {
	if !known(id) || id.ValueString() == "" {
		return env, false
	}
	env, err := client.GetResource[S](ctx, d.client, org, project, kind, id.ValueString())
	switch {
	case client.IsNotFound(err):
		diags.AddAttributeError(attr, label+" not found",
			fmt.Sprintf("There is no %s %q in project %q of organization %q.", label, id.ValueString(), project, org))
		return env, false
	case err != nil:
		return env, false
	case env.Status.Phase == client.PhaseDeleting, env.Status.Phase == client.PhaseError:
		diags.AddAttributeError(attr, label+" can't be used",
			strings.TrimSpace(fmt.Sprintf("%s %q is in phase %s. %s", label, id.ValueString(), env.Status.Phase, env.Status.Message)))
		return env, false
	}
	return env, true
}

// --- VM ---

func (r *vmResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.data == nil {
		return
	}
	var cfg, plan vmModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	org, project, ok := r.planScope(cfg.Org, cfg.Project, plan.Org, plan.Project)
	if !ok {
		return
	}
	if !req.State.Raw.IsNull() {
		var state vmModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if !plan.FixedIP.Equal(state.FixedIP) || !plan.SubnetID.Equal(state.SubnetID) {
			r.warnAddressInUse(ctx, org, project, state.ID.ValueString(), plan.SubnetID, cfg.FixedIP, &resp.Diagnostics)
		}
		return
	}

	r.data.checkRegion(ctx, cfg.Region, &resp.Diagnostics)
	region := cfg.Region
	subnet, ok := readForPlan[client.SubnetSpec](ctx, r.data, org, project, client.KindSubnets, "Subnet", cfg.SubnetID, path.Root("subnet_id"), &resp.Diagnostics)
	if ok {
		if in := subnet.Status.ObservedString("region"); in != "" {
			if known(cfg.Region) && cfg.Region.ValueString() != in {
				resp.Diagnostics.AddAttributeError(path.Root("region"), "Region differs from the subnet's",
					fmt.Sprintf("Subnet %q is in region %q, so the VM can only run there. Omit region, or choose a subnet in %q.", subnet.Metadata.ID, in, cfg.Region.ValueString()))
			}
			region = types.StringValue(in)
		}
		r.checkAddress(subnet, cfg.FixedIP, &resp.Diagnostics)
	} else if regions := r.data.regionCatalog(ctx); cfg.SubnetID.IsNull() && region.IsNull() && len(regions) > 0 {
		region = types.StringValue(regions[0].ID)
	}
	if known(region) {
		r.checkZone(ctx, region.ValueString(), cfg.Zone, &resp.Diagnostics)
		r.checkImage(ctx, region.ValueString(), cfg.Image, &resp.Diagnostics)
	}
}

func (r *vmResource) checkZone(ctx context.Context, region string, zone types.String, diags *diag.Diagnostics) {
	if zone.ValueString() == "" {
		return
	}
	for _, reg := range r.data.regionCatalog(ctx) {
		if reg.ID != region {
			continue
		}
		var ids []string
		for _, z := range reg.Zones {
			if strings.EqualFold(z.ID, zone.ValueString()) {
				return
			}
			ids = append(ids, z.ID)
		}
		diags.AddAttributeError(path.Root("zone"), "Unknown zone",
			fmt.Sprintf("Region %q has no zone %q. Its zones are: %s.", region, zone.ValueString(), strings.Join(ids, ", ")))
	}
}

func (r *vmResource) checkImage(ctx context.Context, region string, image types.String, diags *diag.Diagnostics) {
	if image.ValueString() == "" {
		return
	}
	var ids []string
	for _, i := range r.data.imageCatalog(ctx, region) {
		if i.ID == image.ValueString() {
			return
		}
		ids = append(ids, i.ID)
	}
	if len(ids) > 0 {
		diags.AddAttributeError(path.Root("image"), "Image not available",
			fmt.Sprintf("Region %q has no image %q. Use one of: %s.", region, image.ValueString(), strings.Join(ids, ", ")))
	}
}

// checkAddress refuses a VM that would get no address on its subnet, or an unusable one.
func (r *vmResource) checkAddress(subnet client.Envelope[client.SubnetSpec], fixedIP types.String, diags *diag.Diagnostics) {
	if fixedIP.IsUnknown() {
		return
	}
	dhcp := r.data.subnetDHCP(subnet)
	if fixedIP.ValueString() == "" {
		if !dhcp {
			diags.AddAttributeError(path.Root("fixed_ip"), "Subnet without DHCP needs a fixed_ip",
				fmt.Sprintf("Subnet %q has no DHCP, so the VM would get no address. Set fixed_ip, or set dhcp = true on the subnet.", subnet.Metadata.ID))
		}
		return
	}
	cidr, err := netip.ParsePrefix(subnet.Spec.CIDR)
	ip, ipErr := netip.ParseAddr(fixedIP.ValueString())
	if err != nil || ipErr != nil {
		return
	}
	why := hostProblem(ip, cidr)
	if why == "" && ip.String() == subnet.Spec.Gateway {
		why = "is the subnet's gateway"
	}
	if lo, hi, ok := dhcpPool(cidr); why == "" && dhcp && ok && inRange(ip, lo, hi) {
		why = fmt.Sprintf("is in the subnet's DHCP pool, %s to %s", lo, hi)
	}
	if why != "" {
		diags.AddAttributeError(path.Root("fixed_ip"), "Unusable fixed_ip", fmt.Sprintf("%s %s. Choose another address in %s.", ip, why, cidr))
	}
}

// warnAddressInUse warns when another VM has the address this one is to be replaced with.
// It is no error: the same plan may free the address first.
func (r *vmResource) warnAddressInUse(ctx context.Context, org, project, self string, subnetID, fixedIP types.String, diags *diag.Diagnostics) {
	if fixedIP.ValueString() == "" || !known(subnetID) {
		return
	}
	vms, err := client.ListResources[client.VMSpec](ctx, r.client(), org, project, client.KindVMs)
	if err != nil {
		return
	}
	for _, vm := range vms {
		if vm.Metadata.ID == self || vm.Spec.SubnetID != subnetID.ValueString() {
			continue
		}
		if ip := fixedIP.ValueString(); bareIP(vm.Spec.IP) == ip || bareIP(vm.Status.ObservedString("address")) == ip {
			diags.AddAttributeWarning(path.Root("fixed_ip"), "fixed_ip is in use",
				fmt.Sprintf("VM %q has the address %s. Unless it gives it up first, this VM is destroyed and its replacement refused.", vm.Metadata.ID, ip))
		}
	}
}

// --- VPC ---

func (r *vpcResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || !req.State.Raw.IsNull() || r.data == nil {
		return
	}
	var plan vpcModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.data.checkRegion(ctx, plan.Region, &resp.Diagnostics)
	checkCIDR(plan.CIDR, &resp.Diagnostics)
}

// --- subnet ---

func (r *subnetResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.data == nil {
		return
	}
	var cfg, plan, state subnetModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	create := req.State.Raw.IsNull()
	if !create {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if !create && !plan.DHCP.IsUnknown() {
		r.data.planDHCP(state.ID.ValueString(), plan.DHCP.ValueBool())
	}
	// Only a change counts: the API leaves a subnet that already has a setting alone.
	dhcpOn := plan.DHCP.ValueBool() && !state.DHCP.ValueBool()
	snatOff := !plan.SNAT.IsUnknown() && !plan.SNAT.ValueBool() && (create || state.SNAT.ValueBool())

	cidr, hasCIDR := netip.Prefix{}, false
	if create {
		cidr, hasCIDR = checkCIDR(plan.CIDR, &resp.Diagnostics)
	} else if p, err := netip.ParsePrefix(plan.CIDR.ValueString()); err == nil {
		cidr, hasCIDR = p, true
	}
	if hasCIDR {
		checkSubnetRange(cidr, plan.Gateway, create, dhcpOn, &resp.Diagnostics)
	}

	if !create && !snatOff {
		return
	}
	org, project, ok := r.planScope(cfg.Org, cfg.Project, plan.Org, plan.Project)
	if !ok {
		return
	}
	vpc, ok := readForPlan[client.VPCSpec](ctx, r.data, org, project, client.KindVPCs, "VPC", plan.VPCID, path.Root("vpc_id"), &resp.Diagnostics)
	if !ok {
		return
	}
	if outer, err := netip.ParsePrefix(vpc.Spec.CIDR); create && hasCIDR && err == nil && (cidr.Bits() < outer.Bits() || !outer.Contains(cidr.Addr())) {
		resp.Diagnostics.AddAttributeError(path.Root("cidr"), "Range outside the VPC",
			fmt.Sprintf("%s is not inside the VPC's range, %s.", cidr, outer))
	}
	if snatOff {
		for _, reg := range r.data.regionCatalog(ctx) {
			if can := reg.Capabilities.SubnetSNAT; reg.ID == vpc.Spec.Region && can != nil && !*can {
				resp.Diagnostics.AddAttributeError(path.Root("snat"), "SNAT can't be turned off here",
					fmt.Sprintf("Subnets in region %q always have internet access. Omit snat, or use a region whose subnet_snat capability is true (see the cloudminator_regions data source).", reg.ID))
			}
		}
	}
}

// checkSubnetRange checks a subnet's range and gateway on create, and what DHCP needs of
// them when it is turned on.
func checkSubnetRange(cidr netip.Prefix, gateway types.String, create, dhcpOn bool, diags *diag.Diagnostics) {
	if create && cidr.Bits() > 30 {
		diags.AddAttributeError(path.Root("cidr"), "Subnet too small", fmt.Sprintf("%s has no room for a gateway and a machine. Use a /30 or larger.", cidr))
		return
	}
	lo, hi, hasPool := dhcpPool(cidr)
	if dhcpOn && !hasPool {
		diags.AddAttributeError(path.Root("dhcp"), "Subnet too small for DHCP",
			fmt.Sprintf("DHCP needs a /%d or larger, and this subnet is %s. Set dhcp = false and give each VM a fixed_ip, or use a larger range.", minDHCPBits, cidr))
	}
	if gateway.ValueString() == "" {
		return
	}
	gw, err := netip.ParseAddr(gateway.ValueString())
	if err != nil {
		diags.AddAttributeError(path.Root("gateway"), "Invalid gateway", fmt.Sprintf("%q is not an IPv4 address.", gateway.ValueString()))
		return
	}
	why := ""
	if create {
		why = hostProblem(gw, cidr)
	}
	if why == "" && dhcpOn && hasPool && inRange(gw, lo, hi) {
		why = fmt.Sprintf("is in the DHCP pool, %s to %s", lo, hi)
	}
	if why != "" {
		diags.AddAttributeError(path.Root("gateway"), "Unusable gateway", fmt.Sprintf("%s %s. Choose another address in %s.", gw, why, cidr))
	}
}

// --- addresses ---

// checkCIDR parses a configured IPv4 range, which must be written as the range itself.
func checkCIDR(v types.String, diags *diag.Diagnostics) (netip.Prefix, bool) {
	if !known(v) {
		return netip.Prefix{}, false
	}
	p, err := netip.ParsePrefix(v.ValueString())
	if err != nil || !p.Addr().Is4() {
		diags.AddAttributeError(path.Root("cidr"), "Invalid range", fmt.Sprintf("%q is not an IPv4 range such as 10.0.0.0/24.", v.ValueString()))
		return p, false
	}
	if p != p.Masked() {
		diags.AddAttributeError(path.Root("cidr"), "Invalid range", fmt.Sprintf("%s is an address inside a range. The range is %s.", p, p.Masked()))
		return p, false
	}
	return p, true
}

// minDHCPBits is the prefix length of the smallest subnet the platform serves DHCP on.
const minDHCPBits = 28

// dhcpPool is the range the platform leases addresses from: .10 to .250 of a /24, with the
// same margins in other sizes, and smaller ones in a /28.
func dhcpPool(cidr netip.Prefix) (lo, hi netip.Addr, ok bool) {
	if !cidr.Addr().Is4() || cidr.Bits() > minDHCPBits {
		return lo, hi, false
	}
	below, above := uint32(10), uint32(5)
	if cidr.Bits() == minDHCPBits {
		below, above = 4, 3
	}
	first, last := bounds(cidr)
	return fromU32(first + below), fromU32(last - above), true
}

// hostProblem says why ip can't be a machine's address in cidr, or "".
func hostProblem(ip netip.Addr, cidr netip.Prefix) string {
	if !cidr.Contains(ip) {
		return "is outside the subnet"
	}
	switch first, last := bounds(cidr); ip {
	case fromU32(first):
		return "is the subnet's network address"
	case fromU32(last):
		return "is the subnet's broadcast address"
	}
	return ""
}

func inRange(ip, lo, hi netip.Addr) bool { return ip.Compare(lo) >= 0 && ip.Compare(hi) <= 0 }

// bounds returns the first and last address of an IPv4 range.
func bounds(cidr netip.Prefix) (first, last uint32) {
	a := cidr.Masked().Addr().As4()
	first = binary.BigEndian.Uint32(a[:])
	return first, first | uint32(1<<(32-cidr.Bits())-1)
}

func fromU32(v uint32) netip.Addr {
	var a [4]byte
	binary.BigEndian.PutUint32(a[:], v)
	return netip.AddrFrom4(a)
}
