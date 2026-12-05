-- Argo CD health for skiff resources: Degraded if any Mac failed it,
-- Progressing until every Mac reporting has applied the current
-- generation, Healthy otherwise. Macs that are asleep simply have not
-- reported yet; a resource no Mac has reported on is Healthy.
--
-- Register it in argocd-cm for each kind, e.g.
--   resource.customizations.health.skiff.kurpuis.com_HomebrewFormula: |
--     <this file>
local hs = {status = "Healthy", message = ""}
if obj.status == nil or obj.status.nodes == nil then
  hs.message = "no Mac has reported yet"
  return hs
end
local failed, pending, applied = {}, {}, 0
for _, n in ipairs(obj.status.nodes) do
  if n.phase == "Failed" or n.phase == "Conflict" then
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
