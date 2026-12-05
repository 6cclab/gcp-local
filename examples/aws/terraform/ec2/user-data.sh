#!/bin/bash
set -eu

authority=${AWS_EC2_METADATA_SERVICE_ENDPOINT#http://}
host=${authority%:*}
port=${authority##*:}

metadata() {
    local method=$1 route=$2 header=$3 message
    exec 3<>"/dev/tcp/$host/$port"
    printf '%s %s HTTP/1.1\r\nHost: %s\r\n%s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n' \
        "$method" "$route" "$authority" "$header" >&3
    message=$(cat <&3)
    exec 3>&-
    [[ $message == "HTTP/1.1 200 "* ]] || return 1
    printf '%s' "${message#*$'\r\n\r\n'}"
}

echo 'EC2 user data ran'
token=$(metadata PUT /latest/api/token 'X-aws-ec2-metadata-token-ttl-seconds: 60')
header="X-aws-ec2-metadata-token: $token"
instance=$(metadata GET /latest/meta-data/instance-id "$header")
role=$(metadata GET /latest/meta-data/iam/security-credentials/ "$header")
credentials=$(metadata GET "/latest/meta-data/iam/security-credentials/$role" "$header")

[[ $instance == i-* && $credentials == *'"Code":"Success"'* &&
    $credentials == *'"AccessKeyId":"ASIA'* && $credentials == *'"Token":"'* ]]
echo "EC2 received role credentials for $role"
