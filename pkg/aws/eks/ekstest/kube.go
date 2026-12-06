package ekstest

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	sdk "github.com/aws/aws-sdk-go-v2/service/eks/types"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Kubernetes connects with the published cluster CA and an EKS bearer token.
func Kubernetes(cluster *sdk.Cluster, token string) (*kubernetes.Clientset, error) {
	if cluster == nil || cluster.Endpoint == nil || cluster.CertificateAuthority == nil || cluster.CertificateAuthority.Data == nil {
		return nil, fmt.Errorf("cluster endpoint and CA are required")
	}
	ca, err := base64.StdEncoding.DecodeString(*cluster.CertificateAuthority.Data)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(&rest.Config{Host: *cluster.Endpoint, BearerToken: token, TLSClientConfig: rest.TLSClientConfig{CAData: ca}})
}

// PodOutput creates a pod and waits for its command to finish.
func PodOutput(ctx context.Context, kube kubernetes.Interface, name, account, script string) (string, error) {
	pods := kube.CoreV1().Pods("default")
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: core.PodSpec{
		RestartPolicy: core.RestartPolicyNever, ServiceAccountName: account,
		Containers: []core.Container{{Name: "test", Image: "python:3.13-slim", Command: []string{"python", "-c", script}}},
	}}
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return "", err
	}
	defer func() { _ = pods.Delete(context.WithoutCancel(ctx), name, metav1.DeleteOptions{}) }()
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		p, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return p.Status.Phase == core.PodSucceeded || p.Status.Phase == core.PodFailed, nil
	})
	if err != nil {
		p, _ := pods.Get(context.WithoutCancel(ctx), name, metav1.GetOptions{})
		return "", fmt.Errorf("wait for pod %s: %w (pod: %+v)", name, err, p)
	}
	raw, err := pods.GetLogs(name, &core.PodLogOptions{Container: "test"}).DoRaw(ctx)
	return strings.TrimSpace(string(raw)), err
}

// CallerIdentityScript obtains workload credentials inside the pod and uses
// them to sign GetCallerIdentity against the injected local edge.
const CallerIdentityScript = `
import datetime
import hashlib
import hmac
import json
import os
import urllib.parse
import urllib.request
import xml.etree.ElementTree as xml

endpoint = os.environ["AWS_ENDPOINT_URL"] + "/"

def assume():
    role = os.getenv("AWS_ROLE_ARN")
    if role:
        with open(os.environ["AWS_WEB_IDENTITY_TOKEN_FILE"]) as token:
            params = {"Action": "AssumeRoleWithWebIdentity", "Version": "2011-06-15",
                      "RoleArn": role, "RoleSessionName": "from-pod",
                      "WebIdentityToken": token.read()}
        with urllib.request.urlopen(endpoint, urllib.parse.urlencode(params).encode()) as response:
            credentials = xml.fromstring(response.read()).find(".//{*}Credentials")
        return [credentials.find("{*}" + key).text for key in
                ("AccessKeyId", "SecretAccessKey", "SessionToken")]

    with open(os.environ["AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"]) as token:
        request = urllib.request.Request(os.environ["AWS_CONTAINER_CREDENTIALS_FULL_URI"],
                                         headers={"Authorization": token.read()})
    with urllib.request.urlopen(request) as response:
        credentials = json.load(response)
    return [credentials[key] for key in ("AccessKeyId", "SecretAccessKey", "Token")]

access_key, secret, token = assume()
now = datetime.datetime.now(datetime.timezone.utc)
stamp, date = now.strftime("%Y%m%dT%H%M%SZ"), now.strftime("%Y%m%d")
region = os.environ["AWS_REGION"]
scope = date + "/" + region + "/sts/aws4_request"
body = b"Action=GetCallerIdentity&Version=2011-06-15"
headers = {
    "content-type": "application/x-www-form-urlencoded",
    "host": urllib.parse.urlsplit(endpoint).netloc,
    "x-amz-date": stamp,
    "x-amz-security-token": token,
}
names = ";".join(sorted(headers))
canonical_headers = "".join(key + ":" + headers[key] + "\n" for key in sorted(headers))
canonical = "\n".join(("POST", "/", "", canonical_headers, names, hashlib.sha256(body).hexdigest()))
message = "\n".join(("AWS4-HMAC-SHA256", stamp, scope, hashlib.sha256(canonical.encode()).hexdigest()))
key = ("AWS4" + secret).encode()
for part in (date, region, "sts", "aws4_request"):
    key = hmac.digest(key, part.encode(), "sha256")
signature = hmac.digest(key, message.encode(), "sha256").hex()
headers["Authorization"] = ("AWS4-HMAC-SHA256 Credential=" + access_key + "/" + scope +
                            ", SignedHeaders=" + names + ", Signature=" + signature)
request = urllib.request.Request(endpoint, body, headers)
with urllib.request.urlopen(request) as response:
    print(xml.fromstring(response.read()).find(".//{*}Arn").text)
`
