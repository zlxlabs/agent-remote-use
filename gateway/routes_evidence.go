package gateway

func init() { registerRoutes(evidenceRoutes()...) }

func evidenceRoutes() []route {
	return []route{
		// aru evidence <lease> --out <dir>：记录与产物字节一起打包成 tar。
		{method: "GET", path: "/v1/leases/{id}/evidence", kinds: agentOrAdmin, fn: handleEvidenceExport},
	}
}
