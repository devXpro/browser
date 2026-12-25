package contract

import "strings"

// BundleID is the id of the hub's bundle: one MCP connector, https://<hub>/mcp/all, that carries the tools of every
// module a person put in it. No module may have it.
const BundleID = "all"

// MaxToolNameBytes is the longest tool name MCP clients take; a tool's BundleName must fit too.
const MaxToolNameBytes = 64

// ServiceWord is the word the bundle names the module's tools by: the id with "-" as "_". Ids hold no "_", so no two
// modules have the same word.
func (m Manifest) ServiceWord() string {
	return strings.ReplaceAll(m.ID, "-", "_")
}

// BundleName is the name tool has in the bundle: the tool's own name when it holds the service word as whole "_"
// parts already ("school_grades" for the word "school"), otherwise the word, "_" and the name ("notes_list" for
// "list"). The module's own door keeps the tool's own name.
func (m Manifest) BundleName(tool string) string {
	word := m.ServiceWord()
	if strings.Contains("_"+tool+"_", "_"+word+"_") {
		return tool
	}
	return word + "_" + tool
}
