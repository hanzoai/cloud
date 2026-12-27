package cms

import "hanzo.ai/cloud/apps/framework"

// paper is a native LaTeX scientific manuscript / technical paper stored in the
// CMS lane. Slug-named (the document name IS the slug, unique per org), governed
// by the four-stage editorial lifecycle (Draft → In Review → Approved → Published),
// and directly linkable to /v1/zoo/models/{id} via zoo_models.
//
// Large LaTeX and BibTeX source fields use framework.FieldLong ("LongText"), the
// canonical long-form text/code type in hanzo.ai/doctype's closed fieldtype set.
func paper() framework.DocType {
	return framework.DocType{
		Name: dtPaper.Name, Module: dtPaper.Module, Autoname: "field:slug", TitleField: "title",
		Fields: []framework.DocField{
			{Fieldname: "title", Fieldtype: framework.FieldData, Label: "Title", Reqd: true, InListView: true},
			{Fieldname: "slug", Fieldtype: framework.FieldData, Label: "Slug", Reqd: true, Unique: true, InListView: true},
			{Fieldname: "status", Fieldtype: framework.FieldSelect, Label: "Status",
				Options: "Draft\nIn Review\nApproved\nPublished", Default: "Draft", InListView: true},
			{Fieldname: "author", Fieldtype: framework.FieldLink, Label: "Author", Options: dtAuthor.String()},
			{Fieldname: "co_authors", Fieldtype: framework.FieldSmall, Label: "Co-Authors"},
			{Fieldname: "published_at", Fieldtype: framework.FieldDatetime, Label: "Published At"},
			{Fieldname: "abstract", Fieldtype: framework.FieldText, Label: "Abstract"},
			{Fieldname: "latex_source", Fieldtype: framework.FieldLong, Label: "LaTeX Source"},
			{Fieldname: "cover_letter_latex", Fieldtype: framework.FieldLong, Label: "Cover Letter LaTeX"},
			{Fieldname: "bibliography_bibtex", Fieldtype: framework.FieldLong, Label: "Bibliography BibTeX"},
			{Fieldname: "preamble_style", Fieldtype: framework.FieldSelect, Label: "Preamble Style",
				Options: "hanzocover\narxiv-standalone\nneurips\nicml\niclr\nieee\ncustom", Default: "hanzocover"},
			{Fieldname: "edition", Fieldtype: framework.FieldSelect, Label: "Edition",
				Options: "review-covered\narxiv-preprint\nboth", Default: "both"},
			{Fieldname: "pdf_artifact", Fieldtype: framework.FieldLink, Label: "PDF Artifact", Options: dtMedia.String()},
			{Fieldname: "preprint_pdf", Fieldtype: framework.FieldLink, Label: "Preprint PDF", Options: dtMedia.String()},
			{Fieldname: "compiled_pdf_sha256", Fieldtype: framework.FieldData, Label: "Compiled PDF SHA-256"},
			{Fieldname: "compile_status", Fieldtype: framework.FieldSelect, Label: "Compile Status",
				Options: "Pending\nCompiled\nFailed", Default: "Pending", InListView: true},
			{Fieldname: "arxiv_id", Fieldtype: framework.FieldData, Label: "arXiv ID"},
			{Fieldname: "arxiv_category", Fieldtype: framework.FieldData, Label: "arXiv Category"},
			{Fieldname: "doi", Fieldtype: framework.FieldData, Label: "DOI"},
			{Fieldname: "hip_refs", Fieldtype: framework.FieldData, Label: "HIP References"},
			{Fieldname: "zoo_models", Fieldtype: framework.FieldData, Label: "Zoo Models"},
			{Fieldname: "track", Fieldtype: framework.FieldSelect, Label: "Track",
				Options: "architecture\nweight_only\nadaptive_zen8\nefficiency\nsafety\nsystems", Default: "architecture", InListView: true},
			{Fieldname: "source_repo", Fieldtype: framework.FieldData, Label: "Source Repo"},
			{Fieldname: "source_path", Fieldtype: framework.FieldData, Label: "Source Path"},
			{Fieldname: "source_sha", Fieldtype: framework.FieldData, Label: "Source SHA"},
			{Fieldname: "tags", Fieldtype: framework.FieldData, Label: "Tags"},
			{Fieldname: "project", Fieldtype: framework.FieldData, Label: "Project"},
			{Fieldname: "channels", Fieldtype: framework.FieldData, Label: "Channels"},
			{Fieldname: "external_ids", Fieldtype: framework.FieldJSON, Label: "External IDs", ReadOnly: true},
		},
		Perms: contentPerms(),
	}
}
