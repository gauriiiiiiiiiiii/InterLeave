# Redmine reads this file from config/. It makes Rails add the tags that
# Interleave needs; Redmine itself is not changed.
config.active_record.query_log_tags_enabled = true
config.active_record.query_log_tags_format = :sqlcommenter
config.active_record.query_log_tags = [{
  route: ->(context) { (c = context[:controller]) && "#{c.controller_path}##{c.action_name}" },
  req: ->(context) { context[:controller]&.request&.request_id }
}]
