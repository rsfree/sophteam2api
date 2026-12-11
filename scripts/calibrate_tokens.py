#!/usr/bin/env python3
"""Measure /code estimates on ai-prod via jump and emit JSON on stdout."""

import argparse
from datetime import datetime, timezone
import hashlib
import json
import shlex
import subprocess
import sys


MODELS = (
    "Auto", "Ultimate", "Fast", "Efficient", "GLM-5.3", "GLM-5.4", "GLM-5.3-Flash",
    "DeepSeek-V4-Pro", "DeepSeek-Flash", "Qwen4-Max", "Qwen3.8-Max", "Qwen3.8-Flash",
    "Kimi-K3.1-Pro", "Kimi-K2.8-Preview", "MiniMax-M4", "MiniMax-M3.1-Flash",
    "Step-5", "MiMo-V2.6-Pro",
)
SHORT_PROMPT = "答一个字"
SUFFIX = "\n只回答：OK"
PASSAGE = (
    "清晨雨停了，街道旁的树叶还挂着水滴。早餐店把一笼热包子端到窗边，"
    "卖花的人把刚到的鲜花分放进几个陶罐。公交车在路口等绿灯，"
    "看报的乘客折起报纸，让另一位乘客坐进靠窗的位置。"
    "傍晚河面起了薄雾，沿岸的路灯一盏接一盏亮了起来。"
    "散步的人经过木桥，听见桥下两只水鸟拍打翅膀。\n"
)
LONG_PROMPT = (PASSAGE * 20)[:1509 - len(SUFFIX)] + SUFFIX
PROMPTS = {"short": SHORT_PROMPT, "long": LONG_PROMPT}
REQUEST_TIMEOUT = 240

REMOTE_SCRIPT = r"""
set +x
set -eu
umask 077
if [[ -z ${SOPHTEAM_ADMIN_KEY:-} && -r /opt/sophteam2api/.env ]]; then
    set -a
    . /opt/sophteam2api/.env >/dev/null 2>&1 || exit 2
    set +a
fi
if [[ -z ${SOPHTEAM_ADMIN_KEY:-} || $SOPHTEAM_ADMIN_KEY == *[$'\r\n']* ]]; then
    printf '%s\n' '缺少或无法使用 SOPHTEAM_ADMIN_KEY' >&2
    exit 2
fi
tmp=$(mktemp -d)
trap 'rm -f "$tmp/body"; rmdir "$tmp"' EXIT

request() {
    local route=$1 curl_error=0 meta
    shift
    meta=$(printf 'Authorization: Bearer %s\n' "$SOPHTEAM_ADMIN_KEY" |
        curl -q --silent --noproxy '*' --max-time "$timeout" --header @- \
        --output "$tmp/body" --write-out '%{http_code}\n%{time_total}\n%header{x-sophteam-credits}\n%header{x-sophteam-duration-ms}\n%header{retry-after}\n.' \
        "$@" "http://127.0.0.1:39430$route") || curl_error=$?
    mapfile -t fields <<< "$meta"
    status=${fields[0]:-000}
    elapsed=${fields[1]:-0}
    credits=${fields[2]:-}
    duration=${fields[3]:-}
    retry_after=${fields[4]:-}
    transport=$curl_error
}

request /panel/api/code/models
catalog='{}'
if [[ $transport == 0 && $status == 200 ]]; then
    if ! catalog=$(jq -ce '
        [.models[] | select((.displayName | type) == "string" and (.priceFactor | type) == "number")
         | {key: (.displayName | ascii_downcase), value: .priceFactor}] | from_entries
    ' "$tmp/body" 2>/dev/null); then
        catalog='{}'
    fi
fi
printf '倍率目录 HTTP %s\n' "$status" >&2
jq -nc --arg http "$status" '{catalog_http_status: ($http | tonumber)}'

for model in "${models[@]}"; do
    factor=$(jq -c --arg model "$model" '.[$model | ascii_downcase]' <<< "$catalog")
    for size in short long; do
        if [[ $size == short ]]; then prompt=$short_prompt; else prompt=$long_prompt; fi
        payload=$(jq -cn --arg model "$model" --arg prompt "$prompt" \
            '{model: $model, messages: [{role: "user", content: $prompt}]}')
        attempts=1
        request /code/v1/chat/completions --header 'Content-Type: application/json' --data-binary "$payload"
        if [[ $transport == 0 && $status == 429 ]] &&
            jq -e '.error.code == "rate_limit_exceeded"' "$tmp/body" >/dev/null 2>&1; then
            delay=60
            if [[ $retry_after =~ ^[1-9][0-9]?$ && $retry_after -le 60 ]]; then delay=$retry_after; fi
            printf '%s %s 命中网关限流，等待 %ss\n' "$model" "$size" "$delay" >&2
            sleep "$delay"
            attempts=2
            request /code/v1/chat/completions --header 'Content-Type: application/json' --data-binary "$payload"
        fi

        if [[ $transport != 0 ]]; then
            error="curl_exit_$transport"
            if [[ $transport == 28 ]]; then error="request_timeout"; fi
            sample=$(jq -nc --arg error "$error" '{error: $error}')
        elif [[ $status != 200 ]]; then
            sample=$(jq -ce '
                (.error.code? // "") as $code
                | ["invalid_api_key", "invalid_request", "unsupported_parameter", "not_found",
                   "model_price_exceeded", "rate_limit_exceeded", "content_filter",
                   "service_unavailable", "invalid_upstream_response", "stream_interrupted",
                   "upstream_timeout", "upstream_error"] as $allowed
                | {error: (if ($allowed | index($code)) == null then "http_error" else $code end)}
            ' "$tmp/body" 2>/dev/null) || sample='{"error":"http_error"}'
        else
            sample=$(jq -ce --arg credits "$credits" --arg duration "$duration" '
                def number: if type == "number" then . else null end;
                def token_count: number | select(. != null and . >= 0 and . == floor);
                def header_number: try tonumber catch null;
                .choices[0].message.content as $content
                | (.usage.prompt_tokens | token_count) as $pt
                | (.usage.completion_tokens | token_count) as $ct
                | select(($content | type) == "string")
                | ([.context_usage_ratio, .usage.context_usage_ratio, ._engine.context_usage_ratio]
                   | map(number) | map(select(. != null)) | first) as $ratio
                | {prompt_tokens: $pt, completion_tokens: $ct,
                   context_usage_ratio: ($ratio // ($pt / 1000000)),
                   ratio_source: (if $ratio == null then "prompt_tokens/1e6" else "response" end),
                   credits: ($credits | header_number), engine_duration_ms: ($duration | header_number),
                   output_chars: ($content | length), output_is_exact_ok: ($content == "OK"),
                   standard_top_level: (keys == ["choices", "created", "id", "model", "object", "usage"])}
            ' "$tmp/body" 2>/dev/null) || sample='{"error":"invalid_completion_schema"}'
        fi
        jq -nc --arg model "$model" --arg size "$size" --arg http "$status" --arg elapsed "$elapsed" \
            --argjson factor "$factor" --argjson attempts "$attempts" --argjson sample "$sample" '
            {model: $model, size: $size, price_factor: $factor, http_status: ($http | tonumber),
             elapsed_ms: (($elapsed | tonumber) * 1000 | round), attempts: $attempts} + $sample'
        printf '%s %s HTTP %s %s\n' "$model" "$size" "$status" "$(jq -r '.error // "ok"' <<< "$sample")" >&2
    done
done
"""


def collect(models):
    assignments = {
        "short_prompt": SHORT_PROMPT, "long_prompt": LONG_PROMPT, "timeout": str(REQUEST_TIMEOUT),
    }
    script = "\n".join(f"{name}={shlex.quote(value)}" for name, value in assignments.items())
    script += "\nmodels=(" + shlex.join(models) + ")\n" + REMOTE_SCRIPT
    command = [
        "ssh", "-T", "-o", "BatchMode=yes", "jump",
        "ssh -T -o BatchMode=yes ai-prod 'bash -s'",
    ]
    completed = subprocess.run(command, input=script.encode("utf-8"), stdout=subprocess.PIPE)
    if completed.returncode:
        raise SystemExit(f"两跳 SSH 采集失败，退出码 {completed.returncode}")
    try:
        rows = [json.loads(line) for line in completed.stdout.splitlines()]
        catalog, *samples = rows
        expected = [(model, size) for model in models for size in PROMPTS]
        if [(s["model"], s["size"]) for s in samples] != expected:
            raise ValueError
        return catalog["catalog_http_status"], samples
    except (ValueError, KeyError, TypeError):
        raise SystemExit("远端返回了无效或不完整的采样数据") from None


def coefficients(short, long):
    if any("error" in sample for sample in (short, long)):
        return {"delta_prompt_tokens": None, "chars_per_estimated_token": None}, None

    delta = long["prompt_tokens"] - short["prompt_tokens"]
    slope = {
        "delta_prompt_tokens": delta,
        "chars_per_estimated_token": (len(LONG_PROMPT) - len(SHORT_PROMPT)) / delta if delta > 0 else None,
    }
    ps, pl = short["prompt_tokens"], long["prompt_tokens"]
    cs, cl = short["completion_tokens"], long["completion_tokens"]
    qs, ql = short["credits"], long["credits"]
    determinant = ps * cl - pl * cs
    if qs is None or ql is None or determinant == 0:
        return slope, None
    return slope, {
        "credits_per_estimated_input_token": (qs * cl - ql * cs) / determinant,
        "credits_per_estimated_output_token": (ps * ql - pl * qs) / determinant,
        "determinant": determinant,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--models", choices=MODELS, nargs="+", default=MODELS,
                        help="仅采集指定模型，默认覆盖任务列出的 18 个模型")
    args = parser.parse_args()
    models = list(dict.fromkeys(args.models))
    started = datetime.now(timezone.utc)
    catalog_status, samples = collect(models)
    results = []
    for short, long in zip(samples[::2], samples[1::2]):
        model = short.pop("model")
        factor = short.pop("price_factor")
        for sample in (short, long):
            sample.pop("size")
        long.pop("model")
        long.pop("price_factor")
        slope, price = coefficients(short, long)
        results.append({"model": model, "price_factor": factor, "short": short, "long": long,
                        **slope, "two_point_credit_fit": price})
    result = {
        "started_at_utc": started.isoformat(timespec="seconds"),
        "finished_at_utc": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "catalog_http_status": catalog_status,
        "request_timeout_seconds": REQUEST_TIMEOUT,
        "prompts": {name: {"characters": len(prompt),
                           "sha256_utf8": hashlib.sha256(prompt.encode("utf-8")).hexdigest()}
                    for name, prompt in PROMPTS.items()},
        "models": results,
    }
    print(json.dumps(result, ensure_ascii=False, allow_nan=False, indent=2))
    return 1 if any("error" in sample for sample in samples) else 0


if __name__ == "__main__":
    sys.exit(main())
