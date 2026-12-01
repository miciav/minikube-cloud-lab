#!/usr/bin/env bash
# Source this file in each Bash or zsh terminal used for the lab.
# It detects rootful Docker or rootless Podman and defines labcompose, cloud, lab and kubectl.

if [ -z "${BASH_VERSION:-}${ZSH_VERSION:-}" ]; then
    printf 'Use Bash or zsh and source scripts/configure.sh.\n' >&2
    return 1 2>/dev/null || exit 1
fi
if { [ -n "${BASH_VERSION:-}" ] && [[ "${BASH_SOURCE[0]}" == "$0" ]]; } ||
   { [ -n "${ZSH_VERSION:-}" ] && [[ "${ZSH_EVAL_CONTEXT:-}" != *:file ]]; }; then
    printf 'Run: source scripts/configure.sh\nThis configures the current shell.\n' >&2
    exit 1
fi

_cloud_lab_configure() {
    if [ -n "${ZSH_VERSION:-}" ]; then
        emulate -L zsh
    fi
    local lab_root lab_uid lab_gid socket_gid env_file entry key lab_script socket_stat runtime cgroup_version
    if [ -n "${ZSH_VERSION:-}" ]; then
        lab_script=${(%):-%x}
    else
        lab_script=${BASH_SOURCE[0]}
    fi
    lab_root=$(CDPATH= builtin cd -- "$(dirname -- "$lab_script")/.." >/dev/null && builtin pwd -P) || return 1
    runtime=$(bash "$lab_root/scripts/detect-runtime.sh" "${CLOUD_RUNTIME:-auto}") || return 1
    printf 'Detected runtime: %s\n' "$runtime"

    if [[ $runtime == podman ]]; then
        # podman-compose may be installed below with pip --user.
        case ":${PATH:-}:" in
            *":$HOME/.local/bin:"*) ;;
            *) PATH="$HOME/.local/bin${PATH:+:$PATH}" ;;
        esac
        export PATH
        # Podman 3 uses CGroupsVersion; newer versions use CgroupsVersion.
        if ! cgroup_version=$(podman info --format '{{.Host.CgroupsVersion}}' 2>/dev/null ||
            podman info --format '{{.Host.CGroupsVersion}}'); then
            printf 'Cannot read the Podman cgroup version. Check podman info.\n' >&2
            return 1
        fi
        if [[ $cgroup_version != v2 ]]; then
            printf 'Rootless resource limits require cgroups v2.\n' >&2
            return 1
        fi
        if [[ -z ${XDG_RUNTIME_DIR:-} || ! -S $XDG_RUNTIME_DIR/podman/podman.sock ]]; then
            printf 'Start the user API socket: systemctl --user start podman.socket\n' >&2
            return 1
        fi
        if [[ ! -e /proc/sys/net/bridge/bridge-nf-call-iptables ]]; then
            printf 'The instructor must load br_netfilter on the VM before running the lab.\n' >&2
            return 1
        fi
        # Install only when neither the standalone command nor a delegated provider works.
        if ! command -v podman-compose >/dev/null 2>&1 && ! podman compose version >/dev/null 2>&1; then
            if ! command -v python3 >/dev/null 2>&1 || ! python3 -m pip --version >/dev/null 2>&1; then
                printf 'Compose is missing. Python 3 with pip is required to install podman-compose without sudo.\n' >&2
                return 1
            fi
            printf 'Installing podman-compose in the current user account...\n'
            python3 -m pip install --user 'podman-compose>=1,<2' || return 1
            if ! command -v podman-compose >/dev/null 2>&1; then
                printf 'podman-compose was not found on PATH after installation; check Python user installation settings.\n' >&2
                return 1
            fi
        fi
    else
        case $(uname -s) in
            Linux) socket_stat=-c ;;
            Darwin) socket_stat=-f ;;
            *) printf 'This configuration supports Linux and macOS with Docker Desktop.\n' >&2; return 1 ;;
        esac
        lab_uid=$(id -u) || return 1
        lab_gid=$(id -g) || return 1
        socket_gid=$(stat "$socket_stat" '%g' /var/run/docker.sock) || {
            printf 'Cannot read the local Docker socket group; check the Docker installation.\n' >&2
            return 1
        }
        # Docker Desktop's mounted VM socket is root:root, independently of the macOS socket group.
        if [[ "$socket_stat" == -f ]]; then socket_gid=0; fi
        env_file="$lab_root/.env"
        if [[ -L "$env_file" || ( -e "$env_file" && ! -f "$env_file" ) ]]; then
            printf 'Refusing to modify .env: it must be a regular file, not a symlink.\n' >&2
            return 1
        fi
        mkdir -p -m 700 "$HOME/.minikube-cloud-lab" "$HOME/.kube" || return 1
        if [[ ! -e "$env_file" ]]; then
            (umask 077; set -C; : > "$env_file") || return 1
        fi
        for entry in "UID=$lab_uid" "GID=$lab_gid" "DOCKER_GID=$socket_gid"; do
            key=${entry%%=*}
            if ! grep -Eq "^[[:space:]]*(export[[:space:]]+)?${key}[[:space:]]*=" "$env_file"; then
                printf '\n%s\n' "$entry" >> "$env_file" || return 1
            fi
        done
        export KUBECONFIG="$HOME/.kube/config"
    fi

    source "$lab_root/scripts/kubectl-forward.sh" || return 1
    CLOUD_LAB_ROOT=$lab_root
    CLOUD_LAB_RUNTIME=$runtime
    export CLOUD_COURSE_PROJECT=${COMPOSE_PROJECT_NAME:-mcl}
    # The function keyword avoids expanding a pre-existing alias in both shells.
    function labcompose {
        if [[ $CLOUD_LAB_RUNTIME == docker ]]; then
            _cloud_lab_with_images docker compose --project-directory "$CLOUD_LAB_ROOT" --env-file "$CLOUD_LAB_ROOT/.env" \
                -f "$CLOUD_LAB_ROOT/compose.yaml" "$@"
        elif command -v podman-compose >/dev/null 2>&1; then
            _cloud_lab_with_images podman-compose -f "$CLOUD_LAB_ROOT/compose.rootless.yaml" "$@"
        else
            _cloud_lab_with_images podman compose -f "$CLOUD_LAB_ROOT/compose.rootless.yaml" "$@"
        fi
    }
    # Lab image references for the checkout's VERSION, one NAME=ref line per variable that
    # neither the environment nor .env sets; overrides such as :dev images keep winning.
    function _cloud_lab_image_env {
        local version entry var re='^[0-9]{4}\.[0-9]{2}\.[0-9]{2}(\.[0-9]+)?$'
        version=$(cat "$CLOUD_LAB_ROOT/VERSION" 2>/dev/null) || return 0
        [[ $version =~ $re ]] || return 0
        for entry in cloud:CLOUD_IMAGE nfs:NFS_IMAGE portal:PORTAL_IMAGE lab:LAB_IMAGE \
            instance-ubuntu:UBUNTU_IMAGE instance-debian:DEBIAN_IMAGE; do
            var=${entry#*:}
            printenv "$var" >/dev/null && continue
            grep -Eq "^[[:space:]]*(export[[:space:]]+)?${var}[[:space:]]*=" "$CLOUD_LAB_ROOT/.env" 2>/dev/null && continue
            printf '%s=ghcr.io/miciav/minikube-cloud-lab/%s:v%s\n' "$var" "${entry%%:*}" "$version"
        done
    }
    # Run a command with the checkout's image references; the subshell keeps them out of the session.
    function _cloud_lab_with_images {
        (
            local pair
            while IFS= read -r pair; do export "$pair"; done < <(_cloud_lab_image_env)
            "$@"
        )
    }
    # One-off tools container (lab, kubectl).
    function _cloud_lab_run {
        if [[ $CLOUD_LAB_RUNTIME == docker ]]; then
            _cloud_lab_with_images docker compose --progress quiet --project-directory "$CLOUD_LAB_ROOT" --env-file "$CLOUD_LAB_ROOT/.env" \
                -f "$CLOUD_LAB_ROOT/compose.yaml" run "$@"
        else
            labcompose --profile tools run "$@"
        fi
    }
    function labtool {
        case ${1:-} in tofu|ansible|ansible-playbook|ssh-keygen|python3) ;; *) echo "Usage: labtool {tofu|ansible|ansible-playbook|ssh-keygen|python3} [args...]" >&2; return 2 ;; esac
        local -a tty_args=()
        [[ -t 0 && -t 1 ]] || tty_args=(-T)
        _cloud_lab_run "${tty_args[@]}" --rm --no-deps --entrypoint lab-tool \
            --volume "$PWD:/workspace" --workdir /workspace lab "$@"
    }
    function tofu { labtool tofu "$@"; }
    function ansible { labtool ansible "$@"; }
    function ansible-playbook { labtool ansible-playbook "$@"; }
    function cloud {
        if [[ $CLOUD_LAB_RUNTIME == podman && ${1:-} == disks && ${2:-} == shell ]]; then
            shift 2
            "$CLOUD_LAB_ROOT/scripts/rootless-disk-shell.sh" "$@"
            return
        fi
        local -a args=(cloud cloud)
        local file=- flag= word
        # Consume only global flags and the two command words before interpreting file options.
        for word in resource action; do
            while [[ $# -gt 0 ]]; do
                case $1 in
                    --api-url) [[ $# -ge 2 ]] || break; args+=("$1" "$2"); shift 2 ;;
                    --api-url=*) args+=("$1"); shift ;;
                    *) break ;;
                esac
            done
            if [[ $word == resource ]]; then
                case ${1:-} in groups) flag=--bootstrap ;; instances) flag=--user-data ;; *) break ;; esac
            elif [[ ${1:-} != create ]]; then
                break
            fi
            args+=("$1"); shift
            if [[ $word == action ]]; then
                while [[ $# -gt 0 ]]; do
                    case $1 in
                        --) break ;;
                        "$flag") [[ $# -ge 2 ]] || break; file=$2; shift; args+=("$flag" -) ;;
                        "$flag="*) file=${1#*=}; args+=("$flag" -) ;;
                        *) args+=("$1") ;;
                    esac
                    shift
                done
            fi
        done
        set -- "${args[@]}" "$@"
        if [[ $file != - ]]; then
            labcompose exec -T "$@" < "$file"
        elif [[ ! -t 0 || ! -t 1 ]]; then
            labcompose exec -T "$@"
        else
            labcompose exec "$@"
        fi
    }
    function _cloud_lab_remove_instance_autoscaling {
        if [[ $CLOUD_LAB_RUNTIME == docker ]]; then
            labcompose --profile instance-autoscaling stop instance-lb instance-metrics instance-autoscaler || return
            labcompose --profile instance-autoscaling rm -f -v instance-lb instance-metrics instance-autoscaler
            return
        fi

        # podman-compose 1.5 has no rm; scope native removal to the running lab's project.
        local project containers id service
        local -a ids=()
        project=$(podman ps --filter network=minikube-cloud-lab-rootless \
            --filter label=com.docker.compose.service=cloud --format '{{.Label "com.docker.compose.project"}}') || return
        if [[ -z $project || $project == *$'\n'* ]]; then
            printf '%s\n' 'Cannot identify the Podman Compose project for instance autoscaling.' >&2
            return 1
        fi
        containers=$(podman ps -a --filter "label=com.docker.compose.project=$project" \
            --format '{{.ID}} {{.Label "com.docker.compose.service"}}') || return
        while read -r id service; do
            case $service in
                instance-lb|instance-metrics|instance-autoscaler) ids+=("$id") ;;
            esac
        done <<< "$containers"
        if [[ -n ${ids[*]:-} ]]; then
            podman rm --ignore -f -v "${ids[@]}"
        fi
    }
    # Remove lab images other than the ones this checkout selects, overrides included.
    # It runs only with a valid VERSION, when all six selected references are known.
    function _cloud_lab_prune_images {
        local -a keep stale
        local line var value ref kept
        while IFS= read -r line; do keep+=("${line#*=}"); done < <(_cloud_lab_image_env)
        for var in CLOUD_IMAGE NFS_IMAGE PORTAL_IMAGE LAB_IMAGE UBUNTU_IMAGE DEBIAN_IMAGE; do
            value=$(printenv "$var") && keep+=("$value")
            value=$(sed -n -E "s/^[[:space:]]*(export[[:space:]]+)?${var}[[:space:]]*=[[:space:]]*['\"]?([^'\"]*)['\"]?[[:space:]]*\$/\2/p" \
                "$CLOUD_LAB_ROOT/.env" 2>/dev/null)
            [[ -n $value ]] && keep+=("${value##*$'\n'}")
        done
        [[ ${#keep[@]} -ge 6 ]] || return 0
        while IFS= read -r ref; do
            # Never touch images of other repositories, even if a runtime ignores the filter.
            [[ $ref == ghcr.io/miciav/minikube-cloud-lab/* && $ref != *:\<none\> ]] || continue
            kept=
            for value in "${keep[@]}"; do [[ $ref == "$value" ]] && kept=1; done
            [[ -n $kept ]] || stale+=("$ref")
        done < <("$CLOUD_LAB_RUNTIME" images --format '{{.Repository}}:{{.Tag}}' \
            --filter 'reference=ghcr.io/miciav/minikube-cloud-lab/*' 2>/dev/null)
        [[ ${#stale[@]} -gt 0 ]] || return 0
        # Images still used by a container stay; the next lab up retries them.
        "$CLOUD_LAB_RUNTIME" rmi "${stale[@]}" >/dev/null 2>&1 || true
        printf 'Removed outdated lab images: %s\n' "${stale[*]}"
    }
    function _cloud_lab_up {
        if ! labcompose up -d cloud; then
            printf '%s\n' 'The cloud did not start. If you just updated the checkout, its images may still be publishing: retry in a few minutes.' >&2
            return 1
        fi
        _cloud_lab_prune_images
        local attempt
        for attempt in {1..60}; do
            if cloud machine-types list >/dev/null 2>&1; then
                printf 'Cloud ready.\n'
                return 0
            fi
            sleep 2
        done
        printf '%s\n' 'The cloud API did not answer within two minutes. Check: labcompose logs cloud' >&2
        return 1
    }
    # Cluster nodes and instances the cloud created; lab down keeps all data while any remains.
    function _cloud_lab_leftovers {
        local network=minikube-cloud-lab nodes instances
        [[ $CLOUD_LAB_RUNTIME == docker ]] || network=minikube-cloud-lab-rootless
        nodes=$("$CLOUD_LAB_RUNTIME" ps -a --filter "network=$network" --filter label=created_by.minikube.sigs.k8s.io=true \
            --format '{{.Names}}') || return
        instances=$("$CLOUD_LAB_RUNTIME" ps -a --filter "network=$network" --filter label=minikube-cloud-lab.instance \
            --format '{{.Label "minikube-cloud-lab.instance"}}') || return
        [[ -z $nodes && -z $instances ]] && return 0
        printf '%s\n' 'lab down erases all lab data, but the cloud still runs:' >&2
        [[ -z $nodes ]] || printf '  cluster nodes: %s\n' "${nodes//$'\n'/ }" >&2
        [[ -z $instances ]] || printf '  instances: %s\n' "${instances//$'\n'/ }" >&2
        printf '%s\n' 'Delete them first (cloud clusters delete NAME, cloud instances delete NAME), then run lab down again.' >&2
        return 1
    }
    function lab {
        case "${1:-}" in
            up|down)
                if [[ $# -ne 1 ]]; then
                    printf 'Usage: lab %s\n' "$1" >&2
                    return 2
                fi
                if [[ $1 == up ]]; then
                    _cloud_lab_up
                else
                    _cloud_lab_leftovers && labcompose down -v
                fi
                return
                ;;
        esac
        case "${2:-}" in
            portal|monitoring)
                # The module runs Compose itself, so it needs the checkout's image references too.
                _cloud_lab_with_images env CLOUD_RUNTIME="$CLOUD_LAB_RUNTIME" python3 "$CLOUD_LAB_ROOT/scripts/console-module.py" "$@"
                return
                ;;
            object-storage|queue|database)
                CLOUD_RUNTIME=$CLOUD_LAB_RUNTIME python3 "$CLOUD_LAB_ROOT/scripts/course-service.py" "$@"
                return
                ;;
        esac
        if [[ $# -ge 2 && $2 == instance-autoscaling ]]; then
            case "$1" in
                install|uninstall)
                    if [[ $# -eq 3 && ( $3 == --help || $3 == -h ) ]]; then
                        printf '%s\n' "lab install instance-autoscaling" \
                            "lab uninstall instance-autoscaling removes every group instance and its local filesystem."
                        return
                    fi
                    [[ $# -eq 2 ]] || return 2
                    if [[ $1 == install ]]; then
                        cloud instance-autoscaling prepare || return
                        local cloud_ip node_prefix relay_octet
                        cloud_ip=$(labcompose exec -T cloud printenv CLOUD_DOCKER_IP) || return
                        node_prefix=${cloud_ip%.*}
                        relay_octet=${node_prefix##*.}
                        [[ -n $relay_octet && $relay_octet != *[!0-9]* ]] || return 1
                        # The middle two hosts of the /23 belong to neither the node pool nor the relay pool.
                        CLOUD_INSTANCE_LB_IP=$node_prefix.255 CLOUD_INSTANCE_METRICS_IP=${node_prefix%.*}.$((10#$relay_octet + 1)).0 \
                            labcompose --profile instance-autoscaling up -d --no-deps --build instance-lb instance-metrics instance-autoscaler || return
                        cloud instance-autoscaling activate
                    else
                        cloud instance-autoscaling begin-removal || return
                        _cloud_lab_remove_instance_autoscaling || return
                        cloud instance-autoscaling finish-removal
                    fi
                    return
                    ;;
            esac
        fi
        _cloud_lab_run --rm lab "$@"
    }
    function kubectl {
        local -a _cloud_forward_ports _cloud_forward_args
        local forward_status
        local -a _cloud_tty=()
        [ -t 1 ] || _cloud_tty=(-T) # no TTY when output is captured, else the runtime adds \r
        if _cloud_kubectl_forward_prepare "$@"; then
            _cloud_lab_run "${_cloud_tty[@]}" --rm --no-deps --entrypoint kubectl "${_cloud_forward_ports[@]}" \
                --volume "$PWD:/workspace" --workdir /workspace kubectl-forward "${_cloud_forward_args[@]}"
            return $?
        else
            forward_status=$?
            [ "$forward_status" = 125 ] || return "$forward_status"
        fi
        _cloud_lab_run "${_cloud_tty[@]}" --rm --entrypoint kubectl \
            --volume "$PWD:/workspace" --workdir /workspace lab "$@"
    }
    unalias labcompose cloud lab kubectl labtool tofu ansible ansible-playbook 2>/dev/null || true
    if [[ $runtime == docker ]]; then
        printf 'Lab configuration ready. Existing .env values were preserved.\n'
        printf 'Start the cloud with: lab up. Optional console: lab install portal\n'
    else
        printf 'Ready. Start: lab up\n'
    fi
    printf 'At the end, delete your clusters and instances, then erase the lab with: lab down\n'
}

if _cloud_lab_configure; then
    unset -f _cloud_lab_configure
else
    unset -f _cloud_lab_configure
    return 1
fi
