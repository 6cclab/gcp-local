import json, sys
from samtranslator.translator.translator import Translator
from samtranslator.parser.parser import Parser
from samtranslator.yaml_helper import yaml_parse

template = yaml_parse(open(sys.argv[1]).read())
policies = {name: "arn:aws:iam::aws:policy/" + name for name in ["AWSLambdaBasicExecutionRole", "AmazonSQSFullAccess"]}
out = Translator(policies, Parser()).translate(template, {})
print(json.dumps(out, indent=2, sort_keys=True))
