package contract

// Usage is a module's GET /hub/v1/usage (manifest `usage: true`, CONTRACT.md "Usage"): the bytes it keeps for each
// account (family) and the bytes that belong to no one, for the superadmin's «Ресурсы» page. Sizes only, never
// content: like counts, they are metadata (SECURITY.md).
type Usage struct {
	Accounts []AccountUsage `json:"accounts"`
	Shared   int64          `json:"shared"`
}

// AccountUsage is one account's bytes in the module.
type AccountUsage struct {
	Account string `json:"account"`
	Bytes   int64  `json:"bytes"`
}
