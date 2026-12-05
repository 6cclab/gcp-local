"""Refresh with --fetch, or regenerate the embedded tables from the pinned snapshots."""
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
apigateway cloudformation rds rds-db route53 ec2 ecs""".split()
# Services with their own snapshot and table (reference_extra.json), so adding
# one doesn't rewrite the others.
EXTRA_SERVICES = """execute-api""".split()


def fetch(entry):
    with urllib.request.urlopen(entry["url"], timeout=30) as response:
        return entry["service"], json.load(response)


def fetch_documents(names, target):
    with urllib.request.urlopen(BASE, timeout=30) as response:
        entries = [entry for entry in json.load(response) if entry["service"] in names]
    if {entry["service"] for entry in entries} != set(names):
        raise ValueError("reference is missing services")
    with concurrent.futures.ThreadPoolExecutor() as executor:
        documents = dict(executor.map(fetch, entries))
    target.write_bytes(gzip.compress(json.dumps(documents, sort_keys=True).encode(), mtime=0))


def table_of(documents):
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
    return table


parser = argparse.ArgumentParser()
parser.add_argument("--fetch", action="store_true")
parser.add_argument("--fetch-extra", action="store_true", help="refresh only the extra services' snapshot")
args = parser.parse_args()
snapshot = HERE / "reference-2026-12-05.json.gz"
extra_snapshot = HERE / "reference-extra-2026-12-05.json.gz"
if args.fetch:
    fetch_documents(SERVICES, snapshot)
if args.fetch or args.fetch_extra:
    fetch_documents(EXTRA_SERVICES, extra_snapshot)
for source, target in ((snapshot, "reference.json"), (extra_snapshot, "reference_extra.json")):
    table = table_of(json.loads(gzip.decompress(source.read_bytes())))
    (HERE.parent / target).write_text(json.dumps(table, sort_keys=True, separators=(",", ":")) + "\n")
