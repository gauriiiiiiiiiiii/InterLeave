DELETE FROM watchers WHERE watchable_type = 'Issue' AND watchable_id = 1 AND user_id = 1;
DELETE FROM versions WHERE name = 'race' AND project_id = (SELECT id FROM projects WHERE identifier = 'p1');
