-- Argo CD health for skiff resources: Degraded if any Mac failed it,
-- Progressing until every Mac reporting has applied the current
-- generation, Healthy otherwise. Macs that are asleep simply have not
-- reported yet; a resource no Mac has reported on is Healthy.
--
-- An entry from a Mac the resource no longer selects by name
-- (kubernetes.io/hostname in nodeSelector) is left out. Only a Mac can
-- write its own entry, so one that was renamed or removed leaves its
-- entries behind for good; without this they would hold the resource at
-- Progressing (or Degraded) forever.
--
-- Register it in argocd-cm for each kind, e.g.
--   resource.customizations.health.skiff.kurpuis.com_HomebrewFormula: |
--     <this file>
local hs = {status = "Healthy", message = ""}
if obj.status == nil or obj.status.nodes == nil then
  hs.message = "no Mac has reported yet"
  return hs
end
local function selectsName(sel, name)
  if sel == nil then
    return true
  end
  local key = "kubernetes.io/hostname"
  if sel.matchLabels ~= nil and sel.matchLabels[key] ~= nil and sel.matchLabels[key] ~= name then
    return false
  end
  for _, e in ipairs(sel.matchExpressions or {}) do
    if e.key == key then
      local found = false
      for _, v in ipairs(e.values or {}) do
        if v == name then
          found = true
        end
      end
      if (e.operator == "In" and not found) or (e.operator == "NotIn" and found) then
        return false
      end
    end
  end
  return true
end
local sel = nil
if obj.spec ~= nil then
  sel = obj.spec.nodeSelector
end
local failed, pending, applied = {}, {}, 0
for _, n in ipairs(obj.status.nodes) do
  if not selectsName(sel, n.name) then
    -- not one of this resource's Macs any more
  elseif n.phase == "Failed" or n.phase == "Conflict" then
    table.insert(failed, n.name .. ": " .. (n.message or n.phase))
  elseif n.phase == "Pending" or (n.observedGeneration or 0) < obj.metadata.generation then
    table.insert(pending, n.name)
  else
    applied = applied + 1
  end
end
if #failed > 0 then
  hs.status = "Degraded"
  hs.message = table.concat(failed, "; ")
elseif #pending > 0 then
  hs.status = "Progressing"
  hs.message = "waiting on " .. table.concat(pending, ", ")
else
  hs.message = applied .. " Mac(s) applied"
end
return hs
