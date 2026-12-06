"""Refresh with --fetch, or regenerate the embedded table from the pinned snapshot."""
import argparse
import concurrent.futures
import gzip
import json
import pathlib
import urllib.request

HERE = pathlib.Path(__file__).resolve().parent
BASE = "https://servicereference.us-east-1.amazonaws.com"
SERVICES = """cloudwatch cognito-idp cognito-identity dynamodb ecr elasticache events firehose iam
kinesis kms lambda logs s3 s3express secretsmanager ses sns sqs ssm states sts
apigateway cloudformation rds rds-db route53 ec2 ecs eks elasticloadbalancing autoscaling execute-api scheduler organizations sso sso-directory identitystore account acm s3tables s3-object-lambda servicediscovery""".split()

def fetch(entry):
    with urllib.request.urlopen(entry["url"], timeout=30) as response:
        return entry["service"], json.load(response)

parser = argparse.ArgumentParser()
parser.add_argument("--fetch", action="store_true")
args = parser.parse_args()
snapshot = HERE / "reference-2026-12-05.json.gz"
if args.fetch:
    with urllib.request.urlopen(BASE, timeout=30) as response:
        entries = [entry for entry in json.load(response) if entry["service"] in SERVICES]
    if {entry["service"] for entry in entries} != set(SERVICES):
        raise ValueError("reference is missing services")
    with concurrent.futures.ThreadPoolExecutor() as executor:
        documents = dict(executor.map(fetch, entries))
    snapshot.write_bytes(gzip.compress(json.dumps(documents, sort_keys=True).encode(), mtime=0))
documents = json.loads(gzip.decompress(snapshot.read_bytes()))
table = {}
for service, document in documents.items():
    resources = {r["Name"]: r["ARNFormats"] for r in document.get("Resources", [])}
    table[service] = {
        action["Name"]: {
            "resources": {
                r["Name"]: resources[r["Name"]]
                for r in action.get("Resources", [])
            },
            "conditions": action.get("ActionConditionKeys", []),
        }
        for action in document["Actions"]
    }
(HERE.parent / "reference.json").write_text(json.dumps(table, sort_keys=True, separators=(",", ":")) + "\n")
