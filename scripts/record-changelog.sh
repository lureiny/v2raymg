#!/bin/bash
# record-changelog.sh - 自动记录 CHANGELOG 条目
# 用法: ./scripts/record-changelog.sh "任务描述" "详细说明"
# 示例: ./scripts/record-changelog.sh "T-999 新增功能" "- 新增 xxx 功能\n- 修复 yyy 问题"

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(dirname "$SCRIPT_DIR")"
CHANGELOG="$PROJECT_ROOT/CHANGELOG.md"

if [ ! -f "$CHANGELOG" ]; then
    echo "Error: CHANGELOG.md not found at $CHANGELOG"
    exit 1
fi

if [ -z "$1" ]; then
    echo "用法: $0 \"任务描述\" \"详细说明\""
    echo "示例: $0 \"T-999 新增功能\" \"- 新增 xxx 功能\n- 修复 yyy 问题\""
    exit 1
fi

TASK_TITLE="$1"
DETAILS="$2"
DATE=$(date +%Y-%m-%d)

# 构建新条目
NEW_ENTRY="## $DATE — $TASK_TITLE"

if [ -n "$DETAILS" ]; then
    # 将多行详细说明格式化（兼容字面 \n）
    DETAILS_FORMATTED=$(printf '%b\n' "$DETAILS" | sed '/^$/d; /^- /!s/^/- /')
    NEW_ENTRY="$NEW_ENTRY
$DETAILS_FORMATTED"
fi

# 找到第一个 ## 条目的行号（# CHANGELOG.md 是一级标题，不会匹配 ^## ）
FIRST_ENTRY_LINE=$(grep -n "^## " "$CHANGELOG" | head -n 1 | cut -d: -f1 || true)

if [ -z "$FIRST_ENTRY_LINE" ]; then
    # 如果没有现有条目，追加到文件末尾
    cat >> "$CHANGELOG" <<EOF

$NEW_ENTRY
EOF
else
    # 在第一个条目之前插入
    HEAD=""
    if [ "$FIRST_ENTRY_LINE" -gt 1 ]; then
        HEAD=$(head -n $((FIRST_ENTRY_LINE - 1)) "$CHANGELOG")
    fi
    TAIL=$(tail -n +"$FIRST_ENTRY_LINE" "$CHANGELOG")

    if [ -n "$HEAD" ]; then
        cat > "$CHANGELOG" <<EOF
$HEAD

$NEW_ENTRY

$TAIL
EOF
    else
        cat > "$CHANGELOG" <<EOF
$NEW_ENTRY

$TAIL
EOF
    fi
fi

echo "已记录: $TASK_TITLE ($DATE)"
