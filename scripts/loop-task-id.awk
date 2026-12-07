# Print the first runnable sprint-contract table row's ID, in file order.
# Usage: awk -f loop-task-id.awk Plans.md
function trim(s) { gsub(/^[[:space:]]+|[[:space:]]+$/, "", s); return s }
{
    line = trim($0)
    if (comment) {
        if (line ~ /-->/) comment = 0
        next
    }
    if (line ~ /^```/ || line ~ /^~~~/) {
        if (!fence) fence = substr(line, 1, 3)
        else if (substr(line, 1, 3) == fence) fence = ""
        next
    }
    if (fence) next
    if (line ~ /^<!--/) {
        comment = (line !~ /-->/)
        next
    }
    if (line !~ /^\|/) { task_table = 0; next }
    sub(/^\|/, "", line)
    sub(/\|$/, "", line)
    gsub(/\\\|/, " ", line) # escaped pipes are cell content, not separators
    n = split(line, cells, "|")
    id = trim(cells[1])
    status = tolower(trim(cells[n]))
    if (status == "status") {
        task_table = (tolower(id) ~ /^(task|id)$/ && n >= 5)
        next
    }
    if (task_table && n >= 5 && id ~ /^[[:alnum:]][[:alnum:]_.-]*$/ && status ~ /^`?cc:(wip|todo)`?([[:space:]]|$)/) {
        print id
        exit
    }
}
