#!/bin/zsh
K="${SOPHTEAM_API_KEY:?请先设置 SOPHTEAM_API_KEY}"
for m in qwen3.7-plus DeepSeek-V4-Pro-0813 Kimi-K2.5 GLM-5.4 MiniMax-M4 qwen4-max Kimi-K3 DeepSeek-V4-Pro-global qwen3.5-flash doubao-seed-2-1-turbo-260628; do
  r=$(curl -s -m 30 -X POST https://www.sophnet.com/api/open-apis/v1/chat/completions \
    -H "Authorization: Bearer $K" -H "Content-Type: application/json" \
    -d "{\"model\":\"$m\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":8,\"stream\":false}" -w "|%{http_code}")
  code=${r##*|}
  body=${r%|*}
  short=$(echo "$body" | head -c 150 | tr -d '\n')
  echo "$m  [$code]  $short"
done
