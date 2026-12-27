package crm

import "hanzo.ai/cloud/apps/framework"

// RoleCRMUser is the operational CRM role the CRM DocTypes grant read/write/
// create/delete. The org owner (System Manager, seeded trust-on-first-use)
// assigns it to teammates via /v1/framework/roles; a role-less member stays
// denied (secure by default).
const RoleCRMUser = "CRM User"

// The CRM DocType set, by address. Each value carries both halves of its
// identity (module "crm" + DocType name), so Link targets and in-process
// framework calls name the same thing.
var (
	DocTypeCompany      = framework.ID{Module: Module, Name: "Company"}
	DocTypeContact      = framework.ID{Module: Module, Name: "Contact"}
	DocTypeLead         = framework.ID{Module: Module, Name: "Lead"}
	DocTypeDeal         = framework.ID{Module: Module, Name: "Deal"}
	DocTypeCampaign     = framework.ID{Module: Module, Name: "Campaign"}
	DocTypeConversation = framework.ID{Module: Module, Name: "Conversation"}
	DocTypeInteraction  = framework.ID{Module: Module, Name: "Interaction"}
	DocTypeOutreach     = framework.ID{Module: Module, Name: "Outreach"}
)

// init registers the CRM DocType model with the framework engine. Installing
// the "crm" module (POST /v1/framework/modules/crm/install) ensures these
// DocTypes exist in the caller's org and projects them onto /v1/mcp.
func init() { framework.RegisterModule(Module, DocTypes()) }

// DocTypes returns the canonical CRM framework model — organizations, contacts,
// leads, deals, outreach campaigns, channel conversations, individual
// interactions, and outreach touch tracking.
func DocTypes() []framework.DocType {
	return []framework.DocType{
		companyDocType(),
		contactDocType(),
		leadDocType(),
		dealDocType(),
		campaignDocType(),
		conversationDocType(),
		interactionDocType(),
		outreachDocType(),
	}
}

func companyDocType() framework.DocType {
	return framework.DocType{
		Name: DocTypeCompany.Name, Module: DocTypeCompany.Module, TitleField: "name",
		Fields: []framework.DocField{
			{Fieldname: "name", Fieldtype: framework.FieldData, Label: "Name", Reqd: true, InListView: true},
			{Fieldname: "domain", Fieldtype: framework.FieldData, Label: "Domain", InListView: true},
			{Fieldname: "industry", Fieldtype: framework.FieldData, Label: "Industry", InListView: true},
			{Fieldname: "size", Fieldtype: framework.FieldSelect, Label: "Size", Options: "1-49\n50-249\n250-999\n1000-4999\n5000+"},
			{Fieldname: "website", Fieldtype: framework.FieldData, Label: "Website"},
			{Fieldname: "country", Fieldtype: framework.FieldData, Label: "Country"},
			{Fieldname: "owner", Fieldtype: framework.FieldData, Label: "Owner", InListView: true},
			{Fieldname: "tags", Fieldtype: framework.FieldData, Label: "Tags"},
			{Fieldname: "notes", Fieldtype: framework.FieldText, Label: "Notes"},
		},
		Perms: crmPerms(),
	}
}

func contactDocType() framework.DocType {
	return framework.DocType{
		Name: DocTypeContact.Name, Module: DocTypeContact.Module, TitleField: "name",
		Fields: []framework.DocField{
			{Fieldname: "name", Fieldtype: framework.FieldData, Label: "Name", Reqd: true, InListView: true},
			{Fieldname: "email", Fieldtype: framework.FieldData, Label: "Email", InListView: true},
			{Fieldname: "phone", Fieldtype: framework.FieldData, Label: "Phone"},
			{Fieldname: "job_title", Fieldtype: framework.FieldData, Label: "Job Title", InListView: true},
			{Fieldname: "company", Fieldtype: framework.FieldLink, Label: "Company", Options: DocTypeCompany.String(), InListView: true},
			{Fieldname: "lifecycle", Fieldtype: framework.FieldSelect, Label: "Lifecycle", Options: "lead\nqualified\ncustomer\npartner\ninvestor\ndisqualified", Default: "lead", InListView: true},
			{Fieldname: "outreach", Fieldtype: framework.FieldSelect, Label: "Outreach Status", Options: "none\nsent\nopened\nclicked\nreplied\nbounced\nunsubscribed", Default: "none", InListView: true},
			{Fieldname: "last_contacted", Fieldtype: framework.FieldDatetime, Label: "Last Contacted"},
			{Fieldname: "source", Fieldtype: framework.FieldData, Label: "Source"},
			{Fieldname: "owner", Fieldtype: framework.FieldData, Label: "Owner"},
			{Fieldname: "tags", Fieldtype: framework.FieldData, Label: "Tags"},
			{Fieldname: "notes", Fieldtype: framework.FieldText, Label: "Notes"},
		},
		Perms: crmPerms(),
	}
}

func leadDocType() framework.DocType {
	return framework.DocType{
		Name: DocTypeLead.Name, Module: DocTypeLead.Module, TitleField: "title",
		Fields: []framework.DocField{
			{Fieldname: "title", Fieldtype: framework.FieldData, Label: "Title", Reqd: true, InListView: true},
			{Fieldname: "email", Fieldtype: framework.FieldData, Label: "Email", InListView: true},
			{Fieldname: "contact_name", Fieldtype: framework.FieldData, Label: "Contact Name"},
			{Fieldname: "company_name", Fieldtype: framework.FieldData, Label: "Company Name"},
			{Fieldname: "contact", Fieldtype: framework.FieldLink, Label: "Contact", Options: DocTypeContact.String()},
			{Fieldname: "company", Fieldtype: framework.FieldLink, Label: "Company", Options: DocTypeCompany.String()},
			{Fieldname: "stage", Fieldtype: framework.FieldSelect, Label: "Stage", Options: "new\ncontacted\nqualified\ndisqualified\nconverted", Default: "new", InListView: true},
			{Fieldname: "program", Fieldtype: framework.FieldData, Label: "Program", InListView: true},
			{Fieldname: "source", Fieldtype: framework.FieldData, Label: "Source"},
			{Fieldname: "public_ref", Fieldtype: framework.FieldData, Label: "Public Ref"},
			{Fieldname: "utm_source", Fieldtype: framework.FieldData, Label: "UTM Source"},
			{Fieldname: "utm_medium", Fieldtype: framework.FieldData, Label: "UTM Medium"},
			{Fieldname: "utm_campaign", Fieldtype: framework.FieldData, Label: "UTM Campaign"},
			{Fieldname: "notes", Fieldtype: framework.FieldText, Label: "Notes"},
		},
		Perms: crmPerms(),
	}
}

func dealDocType() framework.DocType {
	return framework.DocType{
		Name: DocTypeDeal.Name, Module: DocTypeDeal.Module, TitleField: "title",
		Fields: []framework.DocField{
			{Fieldname: "title", Fieldtype: framework.FieldData, Label: "Title", Reqd: true, InListView: true},
			{Fieldname: "contact", Fieldtype: framework.FieldLink, Label: "Contact", Options: DocTypeContact.String(), InListView: true},
			{Fieldname: "company", Fieldtype: framework.FieldLink, Label: "Company", Options: DocTypeCompany.String(), InListView: true},
			{Fieldname: "pipeline", Fieldtype: framework.FieldData, Label: "Pipeline", Default: "sales"},
			{Fieldname: "stage", Fieldtype: framework.FieldSelect, Label: "Stage", Options: "new\nqualified\nproposal\nnegotiation\nwon\nlost", Default: "new", InListView: true},
			{Fieldname: "value", Fieldtype: framework.FieldCurrency, Label: "Value", InListView: true},
			{Fieldname: "currency", Fieldtype: framework.FieldData, Label: "Currency", Default: "USD"},
			{Fieldname: "close_date", Fieldtype: framework.FieldDate, Label: "Close Date"},
			{Fieldname: "owner", Fieldtype: framework.FieldData, Label: "Owner"},
			{Fieldname: "notes", Fieldtype: framework.FieldText, Label: "Notes"},
		},
		Perms: crmPerms(),
	}
}

func campaignDocType() framework.DocType {
	return framework.DocType{
		Name: DocTypeCampaign.Name, Module: DocTypeCampaign.Module, Autoname: "field:slug", TitleField: "title",
		Fields: []framework.DocField{
			{Fieldname: "title", Fieldtype: framework.FieldData, Label: "Title", Reqd: true, InListView: true},
			{Fieldname: "slug", Fieldtype: framework.FieldData, Label: "Slug", Reqd: true, InListView: true},
			{Fieldname: "channel", Fieldtype: framework.FieldData, Label: "Channel", InListView: true},
			{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status", Options: "draft\nactive\npaused\ncompleted\narchived", Default: "draft", InListView: true},
			{Fieldname: "goal", Fieldtype: framework.FieldData, Label: "Goal"},
			{Fieldname: "start_at", Fieldtype: framework.FieldDatetime, Label: "Start At"},
			{Fieldname: "end_at", Fieldtype: framework.FieldDatetime, Label: "End At"},
			{Fieldname: "owner", Fieldtype: framework.FieldData, Label: "Owner"},
			{Fieldname: "notes", Fieldtype: framework.FieldText, Label: "Notes"},
		},
		Perms: crmPerms(),
	}
}

func conversationDocType() framework.DocType {
	return framework.DocType{
		Name: DocTypeConversation.Name, Module: DocTypeConversation.Module, TitleField: "subject",
		Fields: []framework.DocField{
			{Fieldname: "subject", Fieldtype: framework.FieldData, Label: "Subject", Reqd: true, InListView: true},
			{Fieldname: "contact", Fieldtype: framework.FieldLink, Label: "Contact", Options: DocTypeContact.String(), Reqd: true, InListView: true},
			{Fieldname: "company", Fieldtype: framework.FieldLink, Label: "Company", Options: DocTypeCompany.String()},
			{Fieldname: "channel", Fieldtype: framework.FieldData, Label: "Channel", InListView: true},
			{Fieldname: "provider", Fieldtype: framework.FieldData, Label: "Provider", InListView: true},
			{Fieldname: "external_thread_id", Fieldtype: framework.FieldData, Label: "External Thread ID"},
			{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status", Options: "open\npending\nsnoozed\nclosed", Default: "open", InListView: true},
			{Fieldname: "last_message_at", Fieldtype: framework.FieldDatetime, Label: "Last Message At"},
			{Fieldname: "assigned_to", Fieldtype: framework.FieldData, Label: "Assigned To"},
			{Fieldname: "metadata", Fieldtype: framework.FieldJSON, Label: "Metadata"},
		},
		Perms: crmPerms(),
	}
}

// interactionDocType models every individual interaction with a Contact across
// channels and providers (inbound/outbound email, DM, social reply, call,
// meeting, form, chat), linked to its Conversation, Outreach touch, and Deal.
func interactionDocType() framework.DocType {
	return framework.DocType{
		Name: DocTypeInteraction.Name, Module: DocTypeInteraction.Module, TitleField: "subject",
		Fields: []framework.DocField{
			{Fieldname: "subject", Fieldtype: framework.FieldData, Label: "Subject", Reqd: true, InListView: true},
			{Fieldname: "contact", Fieldtype: framework.FieldLink, Label: "Contact", Options: DocTypeContact.String(), Reqd: true, InListView: true},
			{Fieldname: "company", Fieldtype: framework.FieldLink, Label: "Company", Options: DocTypeCompany.String()},
			{Fieldname: "deal", Fieldtype: framework.FieldLink, Label: "Deal", Options: DocTypeDeal.String()},
			{Fieldname: "conversation", Fieldtype: framework.FieldLink, Label: "Conversation", Options: DocTypeConversation.String()},
			{Fieldname: "outreach", Fieldtype: framework.FieldLink, Label: "Outreach", Options: DocTypeOutreach.String()},
			{Fieldname: "kind", Fieldtype: framework.FieldSelect, Label: "Kind", Options: "email\nsms\nwhatsapp\nchat\ncall\nmeeting\nsocial\ndm\ncomment\nform\nnote\norder\ntask\nbooking\nsystem", Default: "email", InListView: true},
			{Fieldname: "direction", Fieldtype: framework.FieldSelect, Label: "Direction", Options: "in\nout", Default: "out", InListView: true},
			{Fieldname: "channel", Fieldtype: framework.FieldData, Label: "Channel", InListView: true},
			{Fieldname: "provider", Fieldtype: framework.FieldData, Label: "Provider"},
			{Fieldname: "external_id", Fieldtype: framework.FieldData, Label: "External ID"},
			{Fieldname: "thread_id", Fieldtype: framework.FieldData, Label: "Thread ID"},
			{Fieldname: "body", Fieldtype: framework.FieldText, Label: "Body"},
			{Fieldname: "occurred_at", Fieldtype: framework.FieldDatetime, Label: "Occurred At", InListView: true},
			{Fieldname: "metadata", Fieldtype: framework.FieldJSON, Label: "Metadata"},
		},
		Perms: crmPerms(),
	}
}

// outreachDocType models an individual outbound touch to a Contact, optionally
// part of a Campaign and threaded onto a Conversation, tracking monotonic
// delivery and reply state.
func outreachDocType() framework.DocType {
	return framework.DocType{
		Name: DocTypeOutreach.Name, Module: DocTypeOutreach.Module, TitleField: "subject",
		Fields: []framework.DocField{
			{Fieldname: "subject", Fieldtype: framework.FieldData, Label: "Subject", Reqd: true, InListView: true},
			{Fieldname: "contact", Fieldtype: framework.FieldLink, Label: "Contact", Options: DocTypeContact.String(), Reqd: true, InListView: true},
			{Fieldname: "company", Fieldtype: framework.FieldLink, Label: "Company", Options: DocTypeCompany.String()},
			{Fieldname: "campaign", Fieldtype: framework.FieldLink, Label: "Campaign", Options: DocTypeCampaign.String(), InListView: true},
			{Fieldname: "conversation", Fieldtype: framework.FieldLink, Label: "Conversation", Options: DocTypeConversation.String()},
			{Fieldname: "channel", Fieldtype: framework.FieldData, Label: "Channel", InListView: true},
			{Fieldname: "provider", Fieldtype: framework.FieldData, Label: "Provider"},
			{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status", Options: "draft\nqueued\nsent\ndelivered\nopened\nclicked\nreplied\nbounced\nunsubscribed\nfailed", Default: "draft", InListView: true},
			{Fieldname: "external_id", Fieldtype: framework.FieldData, Label: "External ID"},
			{Fieldname: "thread_id", Fieldtype: framework.FieldData, Label: "Thread ID"},
			{Fieldname: "body", Fieldtype: framework.FieldText, Label: "Body"},
			{Fieldname: "sent_at", Fieldtype: framework.FieldDatetime, Label: "Sent At", InListView: true},
			{Fieldname: "replied_at", Fieldtype: framework.FieldDatetime, Label: "Replied At"},
			{Fieldname: "metadata", Fieldtype: framework.FieldJSON, Label: "Metadata"},
		},
		Perms: crmPerms(),
	}
}

// crmPerms grants full rights to System Manager and operational CRUD to CRM User.
// A role-less member stays denied (secure by default).
func crmPerms() []framework.DocPerm {
	return []framework.DocPerm{
		{Role: framework.RoleSystemManager, Read: true, Write: true, Create: true, Delete: true, Submit: true, Cancel: true},
		{Role: RoleCRMUser, Read: true, Write: true, Create: true, Delete: true},
	}
}
