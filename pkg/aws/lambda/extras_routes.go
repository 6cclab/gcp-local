package lambda

var layerByARNRoute = route{"GET", "/2018-10-31/layers", "GetLayerVersionByArn", 200}

var extraRoutes = []route{
	{"POST", "/2018-10-31/layers/{LayerName}/versions", "PublishLayerVersion", 201},
	{"GET", "/2018-10-31/layers", "ListLayers", 200},
	{"GET", "/2018-10-31/layers/{LayerName}/versions", "ListLayerVersions", 200},
	{"GET", "/2018-10-31/layers/{LayerName}/versions/{VersionNumber}", "GetLayerVersion", 200},
	layerByARNRoute,
	{"DELETE", "/2018-10-31/layers/{LayerName}/versions/{VersionNumber}", "DeleteLayerVersion", 204},
	{"POST", "/2018-10-31/layers/{LayerName}/versions/{VersionNumber}/policy", "AddLayerVersionPermission", 201},
	{"GET", "/2018-10-31/layers/{LayerName}/versions/{VersionNumber}/policy", "GetLayerVersionPolicy", 200},
	{"DELETE", "/2018-10-31/layers/{LayerName}/versions/{VersionNumber}/policy/{StatementId}", "RemoveLayerVersionPermission", 204},
	{"POST", "/2021-10-31/functions/{FunctionName}/url", "CreateFunctionUrlConfig", 201},
	{"GET", "/2021-10-31/functions/{FunctionName}/url", "GetFunctionUrlConfig", 200},
	{"PUT", "/2021-10-31/functions/{FunctionName}/url", "UpdateFunctionUrlConfig", 200},
	{"DELETE", "/2021-10-31/functions/{FunctionName}/url", "DeleteFunctionUrlConfig", 204},
	{"GET", "/2021-10-31/functions/{FunctionName}/urls", "ListFunctionUrlConfigs", 200},
}
