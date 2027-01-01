#!/bin/sh
# Sentinel installer: wraps the one Helm command. Usage:
#   curl -fsSL https://raw.githubusercontent.com/karimzakzouk/sentinel/v3/scripts/install.sh | sh
# Optional environment: SENTINEL_NAMESPACE (default: sentinel)
set -eu

NS="${SENTINEL_NAMESPACE:-sentinel}"
CHART="oci://ghcr.io/karimzakzouk/charts/sentinel"

for tool in helm kubectl; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "sentinel: '$tool' is required but not installed." >&2
    exit 1
  fi
done

if ! kubectl cluster-info >/dev/null 2>&1; then
  echo "sentinel: kubectl cannot reach a cluster; check your kubeconfig / current context." >&2
  exit 1
fi

if helm status sentinel -n "$NS" >/dev/null 2>&1; then
  echo "sentinel: already installed in namespace $NS; upgrading to the latest published chart."
  helm upgrade sentinel "$CHART" -n "$NS" --reuse-values --wait --timeout 5m
else
  helm install sentinel "$CHART" -n "$NS" --create-namespace --wait --timeout 5m
fi

cat <<MSG

Sentinel is running in observe mode. Next:
  kubectl -n $NS port-forward svc/sentinel-sentinel 8080:8080
  # dashboard http://localhost:8080/   incidents http://localhost:8080/api/v1/incidents
  kubectl -n $NS exec deploy/sentinel-sentinel -- sentinel incidents
  kubectl -n $NS logs deploy/sentinel-sentinel | grep feature   # what is off and how to enable it
MSG
