#!/usr/bin/env bash
# Work out which club-3090 backend should own :80, build a Caddyfile for it,
# and push that config to Caddy's admin API.
#
# Idempotent and cheap: if the generated config is byte-identical to the one
# already applied, nothing is sent. Safe to call on every docker event.
set -uo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib-discover.sh
source "${ROOT}/scripts/lib-discover.sh"

ALIAS="club3090"
ADMIN="127.0.0.1:2019"
STATE="${ROOT}/state"
PINNED="${STATE}/pinned"
PREFERRED="${STATE}/preferred"
APPLIED="${STATE}/Caddyfile.applied"
RETRY_LOCK="${STATE}/.retry.lock"

# Reasoning efforts replaced on the way to a backend: only names the model has
# no level for, each sent as the level the model itself treats it as. A level
# the model has is never touched, nor is "none". Rows are
# "<regex> <from>:<to> ...", matched on "<container> <model>", lower case; the
# first match wins, and a model without a row passes through.
# Levels: `effort.levels` in club-3090 scripts/lib/profiles/models/*.yml, and
# DeepSeek's from its Maya launcher.
EFFORT_RULES=(
	# SGLang (Qwen3.8 only): its template folds high and max itself, and its
	# request validator is unverified for xhigh.
	"^sglang-"
	# low, high, max
	"nemochonk|glm-?5|deepseek minimal:low medium:high xhigh:max"
	# low, medium, high, xhigh
	"glimmer minimal:low max:xhigh"
	# low, high, xhigh
	"qwen4 minimal:low medium:high max:xhigh"
	# high only
	"hy4 minimal:high low:high medium:high xhigh:high max:high"
	# low, medium, xhigh: Qwen3.8 27B and Flash-Next with their fine-tunes
	"qwen3\.?8|flash-next|swift1\.?5|thinkingcap38 minimal:low high:xhigh max:xhigh"
)

# QEngine steering vector added to generation requests that choose none
# themselves, as "<container regex> <vector>"; the first match wins. A client's
# own "steering" (false included) always wins. Empty the list to turn it off.
STEER_MAP=(
	"nemochonk mistral5_refusal"
	"glimmer glimmer_refusal"
)

# Generation slots per engine (conv_gate). Every route to one engine — :80,
# /b/<name>/, /b/<port>/ — draws from the same pool, named by its port.
# Beyond GATE_MAX, requests queue: turns of a conversation already under way
# first, new conversations after (or once they have waited GATE_AGE_AFTER).
# After a turn ends its slot is held GATE_HOLD for that conversation's next
# turn, so an agent running a tool does not lose its place.
GATE_MAX=5
GATE_HOLD=5s
GATE_MAX_WAIT=5m
GATE_AGE_AFTER=30s

# QEngine metrics dashboard. QE_METRICS_PORT publishes it on the host loopback
# (127.0.0.1:9393 by default); this exposes it on the LAN through Caddy. Caddy
# runs with net=host, so it can reach that loopback — but it must listen on a
# DIFFERENT port (docker already holds 9393 on 127.0.0.1). DASH_PORT is the LAN
# port; empty turns the route off. Override with C3_DASH_PORT / C3_DASH_TARGET.
DASH_PORT="${C3_DASH_PORT-8393}"
DASH_TARGET="${C3_DASH_TARGET:-127.0.0.1:9393}"

mkdir -p "$STATE"

log() { echo "[reconcile] $*" >&2; }

# --- the optional API key ----------------------------------------------------
PROXY_KEY=""
if [[ -f "${ROOT}/.env" ]]; then
	# Only PROXY_KEY is read; the file is not sourced, so a stray line in it
	# can never execute.
	PROXY_KEY=$(sed -n 's/^[[:space:]]*PROXY_KEY[[:space:]]*=[[:space:]]*//p' "${ROOT}/.env" | tail -1)
	PROXY_KEY="${PROXY_KEY%\"}"; PROXY_KEY="${PROXY_KEY#\"}"
	PROXY_KEY="${PROXY_KEY%\'}"; PROXY_KEY="${PROXY_KEY#\'}"
fi

# --- discovery ---------------------------------------------------------------
mapfile -t ROWS < <(discover)

PREF=$(read_state "$PREFERRED")
PIN=$(read_state "$PINNED")

ACTIVE_NAME=""; ACTIVE_PORT=""; ACTIVE_MODEL=""; VIA=""
AMBIGUOUS=0

# The standing preference wins whenever its engine is up, then the last
# explicit pick, then a lone backend. See select_active in lib-discover.sh.
SEL=$(printf '%s\n' "${ROWS[@]:-}" | select_active "$PREF" "$PIN")
if [[ -n "$SEL" ]]; then
	IFS=$'\t' read -r VIA ACTIVE_NAME ACTIVE_PORT ACTIVE_MODEL _ <<<"$SEL"
	# Only the self-election is recorded; a preference must not become a pin, or
	# it would keep deciding after the user cleared it.
	[[ "$VIA" == sole ]] && printf '%s\n' "$ACTIVE_NAME" >"$PINNED"
elif [[ ${#ROWS[@]} -gt 1 ]]; then
	# Several backends up and nothing selects one: refuse to guess. /b/<key>/
	# routes stay live so nothing is unreachable, but :80 asks for a decision.
	AMBIGUOUS=1
fi

# --- steering vectors --------------------------------------------------------
# steering_for <container> <port> — the vector to add for this engine, if any.
#
# Only a vector the engine says it has loaded: naming another one is a 400 on
# every request. An engine too busy to answer keeps its last known vector for
# as long as it is the same container start, because switching the steering
# makes every open conversation read its prompt again.
steering_for() {
	local name="$1" port="$2" row re vec="" body started memo
	[[ "$name" =~ ^qengine- ]] || return 0
	for row in "${STEER_MAP[@]:-}"; do
		read -r re vec <<<"$row"
		[[ -n "$re" && "$name" =~ $re ]] && break
		vec=""
	done
	[[ -z "$vec" ]] && return 0

	started=$(docker inspect --format '{{.State.StartedAt}}' "$name" 2>/dev/null)
	memo="${STATE}/steering.${name}"
	if body=$(curl -sf --max-time 3 "http://127.0.0.1:${port}/v1/steering" 2>/dev/null); then
		if printf '%s' "$body" | grep -Eq "\"name\"[[:space:]]*:[[:space:]]*\"${vec}\""; then
			printf '%s\n' "${started} ${vec}" >"$memo"
			printf '%s' "$vec"
		else
			rm -f "$memo"
		fi
	elif [[ -n "$started" && "$(read_state "$memo")" == "${started} ${vec}" ]]; then
		printf '%s' "$vec"
	fi
}

declare -A STEER=()
for row in "${ROWS[@]:-}"; do
	[[ -z "$row" ]] && continue
	IFS=$'\t' read -r n p _ <<<"$row"
	STEER[$n]=$(steering_for "$n" "$p")
done

# --- config signature --------------------------------------------------------
# A fingerprint of everything that shapes the config. It is embedded in the
# /_status body, which means it also shows up in Caddy's live JSON config —
# so "is the running Caddy already serving this config?" becomes a grep.
# That is what makes a bare `docker restart c3proxy-caddy` self-heal: the
# restarted Caddy is back on the bootstrap config, the signature is missing,
# and the next reconcile pushes for real instead of trusting a local cache.
sig_input="key=${PROXY_KEY}|effort=${EFFORT_RULES[*]}|gate=${GATE_MAX}:${GATE_HOLD}:${GATE_MAX_WAIT}:${GATE_AGE_AFTER}|active=${ACTIVE_NAME}:${ACTIVE_PORT}:${ACTIVE_MODEL}|via=${VIA}|pref=${PREF}|amb=${AMBIGUOUS}"
for row in "${ROWS[@]:-}"; do sig_input+="|cand=${row}"; done
for n in "${!STEER[@]}"; do sig_input+="|steer=${n}:${STEER[$n]}"; done
SIG=$(printf '%s' "$sig_input" | sha256sum | cut -c1-16)

# --- JSON helpers ------------------------------------------------------------
jstr() { # minimal JSON string escaping
	local s="$1"
	s="${s//\\/\\\\}"; s="${s//\"/\\\"}"
	printf '"%s"' "$s"
}

status_json() {
	local first=1 out
	out='{"alias":'$(jstr "$ALIAS")
	out+=',"config_id":'$(jstr "$SIG")
	out+=',"key_required":'
	if [[ -n "$PROXY_KEY" ]]; then out+='true'; else out+='false'; fi
	out+=',"ambiguous":'
	if [[ $AMBIGUOUS -eq 1 ]]; then out+='true'; else out+='false'; fi
	out+=',"preferred":'
	if [[ -n "$PREF" ]]; then out+=$(jstr "$PREF"); else out+='null'; fi
	out+=',"selected_by":'
	if [[ -n "$VIA" ]]; then out+=$(jstr "$VIA"); else out+='null'; fi
	if [[ -n "$ACTIVE_NAME" ]]; then
		out+=',"active":{"container":'$(jstr "$ACTIVE_NAME")',"port":'"$ACTIVE_PORT"',"model":'$(jstr "$ACTIVE_MODEL")'}'
	else
		out+=',"active":null'
	fi
	out+=',"candidates":['
	for row in "${ROWS[@]:-}"; do
		[[ -z "$row" ]] && continue
		IFS=$'\t' read -r n p m u <<<"$row"
		[[ $first -eq 0 ]] && out+=','
		first=0
		out+='{"container":'$(jstr "$n")',"port":'"$p"',"model":'$(jstr "$m")',"uptime":'$(jstr "$u")',"path":'$(jstr "/b/${p}/")'}'
	done
	out+=']}'
	printf '%s' "$out"
}

# --- Caddyfile generation ----------------------------------------------------
effort_directive() { # <container> <model>
	local rule re pairs pair subject="${1,,} ${2,,}"
	for rule in "${EFFORT_RULES[@]:-}"; do
		read -r re pairs <<<"$rule"
		[[ -n "$re" && "$subject" =~ $re ]] || continue
		for pair in $pairs; do
			printf 'effort_map %s %s\n' "${pair%%:*}" "${pair#*:}"
		done
		return 0
	done
}

steering_directive() { # <container>
	[[ -n "${STEER[$1]:-}" ]] && printf 'steering %s' "${STEER[$1]}"
}

gate_block() { # <port>
	cat <<-EOF
		conv_gate ${1} {
			max_inflight ${GATE_MAX}
			hold ${GATE_HOLD}
			max_wait ${GATE_MAX_WAIT}
			age_after ${GATE_AGE_AFTER}
		}
	EOF
}

# handle blocks are mutually exclusive and evaluated in written order, so the
# auth gate simply goes first.
gen_caddyfile() {
	cat <<-EOF
	# GENERATED by scripts/reconcile.sh — do not edit; edits are overwritten.
	{
		admin ${ADMIN}
		auto_https off
		order model_alias before reverse_proxy
		order conv_gate after model_alias
		order conv_gate_status before respond
		log {
			output stderr
			level ERROR
		}
	}

	:80 {
	EOF

	if [[ -n "$PROXY_KEY" ]]; then
		cat <<-EOF
			@unauth {
				not header Authorization "Bearer ${PROXY_KEY}"
				not header X-Api-Key "${PROXY_KEY}"
			}
			handle @unauth {
				header Content-Type application/json
				respond \`{"error":{"message":"unauthorized: send Authorization: Bearer <key> or x-api-key: <key>","type":"invalid_request_error","code":401}}\` 401
			}

		EOF
	fi

	cat <<-EOF
		handle /_status {
			header Content-Type application/json
			respond \`$(status_json)\` 200
		}

		handle /_gate {
			conv_gate_status
		}

	EOF

	# One route per backend, keyed by both container name and port.
	for row in "${ROWS[@]:-}"; do
		[[ -z "$row" ]] && continue
		IFS=$'\t' read -r n p m _ <<<"$row"
		for key in "$n" "$p"; do
			cat <<-EOF
				handle_path /b/${key}/* {
					model_alias {
						alias ${ALIAS}
						target "${m}"
						expose_alias
						$(effort_directive "$n" "$m")
						$(steering_directive "$n")
					}
					$(gate_block "$p")
					reverse_proxy 127.0.0.1:${p}
				}

			EOF
		done
	done

	# Catch-all: the active backend, or an explanatory 503.
	if [[ -n "$ACTIVE_NAME" ]]; then
		cat <<-EOF
			handle {
				model_alias {
					alias ${ALIAS}
					target "${ACTIVE_MODEL}"
					expose_alias
					$(effort_directive "$ACTIVE_NAME" "$ACTIVE_MODEL")
					$(steering_directive "$ACTIVE_NAME")
				}
				$(gate_block "$ACTIVE_PORT")
				reverse_proxy 127.0.0.1:${ACTIVE_PORT}
			}
		}
		EOF
	elif [[ $AMBIGUOUS -eq 1 ]]; then
		local list=""
		for row in "${ROWS[@]}"; do
			IFS=$'\t' read -r n p m _ <<<"$row"
			list+="${n} (:${p}, ${m}); "
		done
		cat <<-EOF
			handle {
				header Content-Type application/json
				respond \`{"error":{"message":"several club-3090 backends are running and none is preferred or pinned — run 'llmroute' to choose one, or 'llmroute prefer <name>' to make it stick. Candidates: ${list%; }","type":"service_unavailable","code":503}}\` 503
			}
		}
		EOF
	else
		cat <<-EOF
			handle {
				header Content-Type application/json
				respond \`{"error":{"message":"no club-3090 backend is running","type":"service_unavailable","code":503}}\` 503
			}
		}
		EOF
	fi

	# QEngine metrics dashboard on the LAN (separate listener; ws upgrades pass
	# through reverse_proxy automatically). No API key: read-only metrics.
	if [[ -n "$DASH_PORT" ]]; then
		cat <<-EOF

			:${DASH_PORT} {
				reverse_proxy ${DASH_TARGET}
			}
		EOF
	fi
}

# --- apply -------------------------------------------------------------------
NEW=$(gen_caddyfile)

# C3_PRINT=1 dumps the config that would be applied and exits — used by the
# test suite and handy when debugging a route.
if [[ "${C3_PRINT:-0}" == "1" ]]; then
	printf '%s\n' "$NEW"
	exit 0
fi

if curl -s --max-time 5 "http://${ADMIN}/config/" 2>/dev/null | grep -q "$SIG"; then
	log "config unchanged"
	printf '%s' "$NEW" >"$APPLIED"
else
	if printf '%s' "$NEW" | curl -sS -X POST "http://${ADMIN}/load" \
		-H 'Content-Type: text/caddyfile' --data-binary @- >/dev/null; then
		printf '%s' "$NEW" >"$APPLIED"
		if [[ -n "$ACTIVE_NAME" ]]; then
			log ":80 => :${ACTIVE_PORT} ${ACTIVE_NAME} (${ACTIVE_MODEL}) [${VIA}]"
		elif [[ $AMBIGUOUS -eq 1 ]]; then
			log "${#ROWS[@]} backends running, none preferred or pinned — run llmroute"
		else
			log "no backend running"
		fi
	else
		log "admin API refused the config (is the caddy container up?)"
		exit 1
	fi
fi

# A backend that is still loading reports a fallback model name. Come back
# once for the real one. mkdir is the lock: only one retry can be in flight.
if [[ -n "$ACTIVE_PORT" ]] && ! endpoint_ready "$ACTIVE_PORT"; then
	if mkdir "$RETRY_LOCK" 2>/dev/null; then
		log "backend still booting; re-checking in 15s"
		( sleep 15; rmdir "$RETRY_LOCK" 2>/dev/null; "$0" >/dev/null 2>&1 ) &
		disown 2>/dev/null || true
	fi
fi
