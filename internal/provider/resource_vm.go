package provider

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/cloudminator/terraform-provider-cloudminator/internal/client"
)

// vmUpdatable: name+tags via :update, size+disk_gb via :resize, running via
// :start/:stop. Everything else forces replacement.
// Extend this set when the API's :update accepts more fields.
var vmUpdatable = updatable{"name": true, "tags": true, "size": true, "disk_gb": true, "running": true}

var (
	_ resource.Resource                   = &vmResource{}
	_ resource.ResourceWithConfigure      = &vmResource{}
	_ resource.ResourceWithImportState    = &vmResource{}
	_ resource.ResourceWithModifyPlan     = &vmResource{}
	_ resource.ResourceWithValidateConfig = &vmResource{}
)

// NewVMResource is the cloudminator_vm factory.
func NewVMResource() resource.Resource { return &vmResource{} }

type vmResource struct{ base }

type vmModel struct {
	ID        types.String   `tfsdk:"id"`
	Org       types.String   `tfsdk:"org"`
	Project   types.String   `tfsdk:"project"`
	Name      types.String   `tfsdk:"name"`
	Tags      types.Map      `tfsdk:"tags"`
	Image     types.String   `tfsdk:"image"`
	Size      types.String   `tfsdk:"size"`
	DiskGB    types.Int64    `tfsdk:"disk_gb"`
	Region    types.String   `tfsdk:"region"`
	Zone      types.String   `tfsdk:"zone"`
	SSHKeys   types.List     `tfsdk:"ssh_keys"`
	User      types.String   `tfsdk:"user"`
	UserData  types.String   `tfsdk:"user_data"`
	SubnetID  types.String   `tfsdk:"subnet_id"`
	FixedIP   types.String   `tfsdk:"fixed_ip"`
	Running   types.Bool     `tfsdk:"running"`
	PrivateIP types.String   `tfsdk:"private_ip"`
	Phase     types.String   `tfsdk:"phase"`
	Timeouts  timeouts.Value `tfsdk:"timeouts"`
}

func (r *vmResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vm"
}

func (r *vmResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.configure(req.ProviderData, &resp.Diagnostics)
}

func (r *vmResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	u := vmUpdatable
	resp.Schema = schema.Schema{
		MarkdownDescription: "A virtual machine. `name`, `tags`, `size`, a larger `disk_gb` and `running` change in place; " +
			"everything else (including shrinking the disk) replaces the VM.\n\n" +
			"A VM without `subnet_id` goes on its project's default network. Terraform does not manage that network: " +
			"it stays when the VM is destroyed, and is removed with the project.",
		Attributes: map[string]schema.Attribute{
			"id":      idAttr("Server-assigned VM id (`vm-…`)."),
			"org":     orgAttr(),
			"project": projectAttr(),
			"name": schema.StringAttribute{
				MarkdownDescription: "Display name. Not unique and not part of the VM's identity.",
				Required:            true,
				PlanModifiers:       u.str("name"),
			},
			"tags": tagsAttr(u),
			"image": schema.StringAttribute{
				MarkdownDescription: "OS image id (see the `cloudminator_images` data source).",
				Required:            true,
				PlanModifiers:       u.str("image"),
			},
			"size": schema.StringAttribute{
				MarkdownDescription: "Instance size, e.g. `2c-4g` (see the `size` of `cloudminator_flavors`). " +
					"On a running VM a resize takes effect at its next restart.",
				Required:      true,
				PlanModifiers: u.str("size"),
			},
			"disk_gb": schema.Int64Attribute{
				MarkdownDescription: "Boot disk size in GB. Growing it is in place; shrinking it replaces the VM.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: u.int64("disk_gb",
					int64planmodifier.UseStateForUnknown(),
					int64planmodifier.RequiresReplaceIf(diskShrinks, "Shrinking a disk replaces the VM.", "Shrinking a disk replaces the VM."),
				),
			},
			"region": optionalComputedString(u, "region", "Region id. Defaults to the subnet's region when `subnet_id` is set, and must not differ from it; otherwise to the platform's first region."),
			"zone":   optionalComputedString(u, "zone", "Zone id within the region. Empty lets the platform choose."),
			"ssh_keys": schema.ListAttribute{
				MarkdownDescription: "SSH public keys (authorized_keys lines) installed by cloud-init.",
				ElementType:         types.StringType,
				Optional:            true,
				PlanModifiers:       u.list("ssh_keys"),
			},
			"user": schema.StringAttribute{
				MarkdownDescription: "Cloud-init login user.",
				Optional:            true,
				PlanModifiers:       u.str("user"),
			},
			"user_data": schema.StringAttribute{
				MarkdownDescription: "Cloud-init user-data. Treated as sensitive because it often carries join tokens.",
				Optional:            true,
				Sensitive:           true,
				PlanModifiers:       u.str("user_data"),
			},
			"subnet_id": optionalComputedString(u, "subnet_id", "Subnet to put the VM on (`cloudminator_subnet.id`). "+
				"Omit it to use the project's default network in the VM's region, which the platform creates when it is first needed; "+
				"the attribute then holds that subnet's id. Removing the argument later leaves the VM where it is until something else replaces it."),
			"fixed_ip": optionalComputedString(u, "fixed_ip", "Private IPv4 address to give the VM, e.g. `10.0.0.5`. Needs `subnet_id`. "+
				"It must be a free address inside the subnet and, when the subnet has DHCP, outside its DHCP pool (`.2`–`.9` of a /24 are free). "+
				"Omit it to get an address from DHCP; on a subnet with `dhcp = false` it is required. `private_ip` is the resulting address either way."),
			"running": schema.BoolAttribute{
				MarkdownDescription: "Desired power state. Defaults to `true`.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
				PlanModifiers:       u.boolean("running"),
			},
			"private_ip": computedString("The VM's private IPv4 address."),
			"phase":      phaseAttr(),
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{Create: true, Update: true, Delete: true}),
		},
	}
}

func (r *vmResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg vmModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfg.SubnetID.IsNull() && !cfg.SubnetID.IsUnknown() && cfg.SubnetID.ValueString() == "" {
		resp.Diagnostics.AddAttributeError(path.Root("subnet_id"), "Empty subnet_id",
			"Omit subnet_id, or set it to null, to use the project's default network.")
	}
	ip := cfg.FixedIP.ValueString() // "" when null or unknown
	if ip == "" {
		return
	}
	if cfg.SubnetID.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("fixed_ip"), "fixed_ip needs subnet_id",
			"A fixed address is one inside a subnet you choose. Set subnet_id as well, or omit fixed_ip to get an address from DHCP.")
	}
	if a, err := netip.ParseAddr(ip); err != nil || !a.Is4() {
		resp.Diagnostics.AddAttributeError(path.Root("fixed_ip"), "Invalid fixed_ip",
			fmt.Sprintf("%q is not an IPv4 address such as 10.0.0.5, without a prefix length.", ip))
	}
}

// diskShrinks replaces the VM when disk_gb decreases (the backend can only grow a disk).
func diskShrinks(_ context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	resp.RequiresReplace = req.PlanValue.ValueInt64() < req.StateValue.ValueInt64()
}

func (r *vmResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan vmModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout, d := plan.Timeouts.Create(ctx, defaultCreateTimeout)
	resp.Diagnostics.Append(d...)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	org := r.resolveOrg(plan.Org, &resp.Diagnostics)
	project := r.resolveProject(plan.Project)
	spec := client.VMSpec{
		Image:    plan.Image.ValueString(),
		Size:     plan.Size.ValueString(),
		Region:   plan.Region.ValueString(),
		Zone:     plan.Zone.ValueString(),
		DiskGB:   plan.DiskGB.ValueInt64(),
		User:     plan.User.ValueString(),
		UserData: plan.UserData.ValueString(),
		SubnetID: plan.SubnetID.ValueString(),
		IP:       plan.FixedIP.ValueString(),
	}
	if !plan.SSHKeys.IsNull() && !plan.SSHKeys.IsUnknown() {
		resp.Diagnostics.Append(plan.SSHKeys.ElementsAs(ctx, &spec.SSHKeys, false)...)
	}
	tags := tagsToAPI(ctx, plan.Tags, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	env, err := client.CreateResource[client.VMSpec](ctx, r.client(), org, project, client.KindVMs,
		client.CreateRequest[client.VMSpec]{Name: plan.Name.ValueString(), Tags: tags, Spec: spec})
	if err != nil {
		resp.Diagnostics.AddError("Error creating VM", err.Error())
		return
	}
	plan.ID = types.StringValue(env.Metadata.ID)
	plan.Org = types.StringValue(org)
	plan.Project = types.StringValue(project)
	// Persist the id immediately so a failed wait does not orphan the VM.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, pathID, plan.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, pathOrg, plan.Org)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, pathProject, plan.Project)...)

	env, err = client.WaitForPhase[client.VMSpec](ctx, r.client(), org, project, client.KindVMs, env.Metadata.ID)
	if err != nil {
		resp.Diagnostics.AddError("Error waiting for VM to become ready", err.Error())
		return
	}
	if !plan.Running.ValueBool() && env.Status.Phase != client.PhaseStopped {
		if err := client.Act(ctx, r.client(), org, project, client.KindVMs, env.Metadata.ID, "stop", nil, &env); err != nil {
			resp.Diagnostics.AddError("Error stopping VM", err.Error())
			return
		}
	}
	r.toState(ctx, env, &plan)
	warnSimulated(fmt.Sprintf("VM %q", env.Metadata.ID), env.Status.ObservedBool("simulated"), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *vmResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state vmModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	env, err := client.GetResource[client.VMSpec](ctx, r.client(), state.Org.ValueString(), state.Project.ValueString(), client.KindVMs, state.ID.ValueString())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Error reading VM", err.Error())
		return
	}
	r.toState(ctx, env, &state)
	warnSimulated(fmt.Sprintf("VM %q", env.Metadata.ID), env.Status.ObservedBool("simulated"), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *vmResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state vmModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout, d := plan.Timeouts.Update(ctx, defaultUpdateTimeout)
	resp.Diagnostics.Append(d...)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := r.client()
	org, project, id := state.Org.ValueString(), state.Project.ValueString(), state.ID.ValueString()

	if !plan.Name.Equal(state.Name) || !plan.Tags.Equal(state.Tags) {
		body := map[string]any{"name": plan.Name.ValueString(), "tags": tagsToUpdate(ctx, plan.Tags, &resp.Diagnostics)}
		if resp.Diagnostics.HasError() {
			return
		}
		if _, err := client.UpdateResource[client.VMSpec](ctx, c, org, project, client.KindVMs, id, body); err != nil {
			resp.Diagnostics.AddError("Error updating VM", err.Error())
			return
		}
	}
	if !plan.Size.Equal(state.Size) || (!plan.DiskGB.IsUnknown() && !plan.DiskGB.Equal(state.DiskGB)) {
		body := map[string]any{}
		if !plan.Size.Equal(state.Size) {
			body["size"] = plan.Size.ValueString()
		}
		if !plan.DiskGB.IsUnknown() && !plan.DiskGB.Equal(state.DiskGB) {
			body["diskGB"] = plan.DiskGB.ValueInt64()
		}
		var env client.Envelope[client.VMSpec]
		if err := client.Act(ctx, c, org, project, client.KindVMs, id, "resize", body, &env); err != nil {
			resp.Diagnostics.AddError("Error resizing VM", err.Error())
			return
		}
		if _, pending := env.Status.Observed["pendingRestart"]; pending && plan.Running.ValueBool() {
			resp.Diagnostics.AddWarning("VM resize pending restart",
				"The new size is recorded but takes effect the next time the VM restarts.")
		}
	}
	if !plan.Running.Equal(state.Running) {
		action := "stop"
		if plan.Running.ValueBool() {
			action = "start"
		}
		if err := client.Act(ctx, c, org, project, client.KindVMs, id, action, nil, nil); err != nil {
			resp.Diagnostics.AddError("Error changing VM power state", err.Error())
			return
		}
	}

	env, err := client.GetResource[client.VMSpec](ctx, c, org, project, client.KindVMs, id)
	if err != nil {
		resp.Diagnostics.AddError("Error reading VM after update", err.Error())
		return
	}
	plan.ID, plan.Org, plan.Project = state.ID, state.Org, state.Project
	r.toState(ctx, env, &plan)
	warnSimulated(fmt.Sprintf("VM %q", env.Metadata.ID), env.Status.ObservedBool("simulated"), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *vmResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state vmModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout, d := state.Timeouts.Delete(ctx, defaultDeleteTimeout)
	resp.Diagnostics.Append(d...)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	org, project, id := state.Org.ValueString(), state.Project.ValueString(), state.ID.ValueString()
	if err := client.DeleteResource(ctx, r.client(), org, project, client.KindVMs, id); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Error deleting VM", err.Error())
		return
	}
	if err := client.WaitForDeleted[client.VMSpec](ctx, r.client(), org, project, client.KindVMs, id); err != nil {
		resp.Diagnostics.AddError("Error waiting for VM deletion", err.Error())
	}
}

func (r *vmResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importScoped(ctx, req, resp)
}

// toState copies the server envelope into the model. Write-only / user-shaped
// inputs (user_data, ssh_keys) keep the configured value when the server's
// form is equivalent.
func (r *vmResource) toState(_ context.Context, env client.Envelope[client.VMSpec], m *vmModel) {
	s := env.Spec
	m.ID = types.StringValue(env.Metadata.ID)
	m.Org = types.StringValue(env.Metadata.Org)
	m.Project = types.StringValue(env.Metadata.Project)
	m.Name = types.StringValue(env.Metadata.Name)
	m.Tags = tagsFromAPI(env.Metadata.Tags, m.Tags)
	m.Image = types.StringValue(s.Image)
	m.Size = types.StringValue(s.Size)
	m.DiskGB = types.Int64Value(s.DiskGB)
	m.Region = types.StringValue(s.Region)
	m.Zone = types.StringValue(s.Zone)
	m.User = optString(s.User)
	m.SubnetID = optString(s.SubnetID)
	m.FixedIP = types.StringValue(bareIP(s.IP))
	if m.SSHKeys.IsNull() || m.SSHKeys.IsUnknown() {
		if len(s.SSHKeys) > 0 {
			m.SSHKeys, _ = types.ListValueFrom(context.Background(), types.StringType, s.SSHKeys)
		} else {
			m.SSHKeys = types.ListNull(types.StringType)
		}
	}
	if m.UserData.IsUnknown() || (m.UserData.IsNull() && s.UserData != "") {
		m.UserData = optString(s.UserData)
	}
	m.Running = types.BoolValue(env.Status.Phase != client.PhaseStopped)
	m.PrivateIP = types.StringValue(env.Status.ObservedString("address"))
	m.Phase = types.StringValue(env.Status.Phase)
}

// bareIP cuts the prefix length off an address: the API stores a fixed IP with that of
// its subnet ("10.0.0.5/24").
func bareIP(s string) string {
	addr, _, _ := strings.Cut(s, "/")
	return addr
}
