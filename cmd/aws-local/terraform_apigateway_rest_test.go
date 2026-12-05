package main

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "apigateway-rest", resources: 37,
		imports: []importCheck{
			{"aws_api_gateway_domain_name.shop", "shop.example.com", []string{"shop.example.com", "REGIONAL"}},
			{"aws_api_gateway_base_path_mapping.shop", "shop.example.com/v1", []string{"v1", "prod"}},
		},
	})
}
