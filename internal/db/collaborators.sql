-- The people associated with the project, which is applied on every migration.
-- Rows removed from here are not removed from the database, so set them to
-- inactive instead.
--
-- The current members are from the repository's collaborators on GitHub, where
-- admin, maintain and write are maintainer, and triage is triage. Bots are left
-- out so they never count as a reply. GitHub only returns current access, so
-- those who are no longer active are maintained by hand.
insert into collaborators (login, role, active) values
    ('viceice', 'maintainer', 1),
    ('jamietanna', 'maintainer', 1),
    ('secustor', 'maintainer', 1),
    ('RahulGautamSingh', 'triage', 1),
    ('zharinov', 'triage', 1),
    ('Churro', 'triage', 1),
    ('setchy', 'triage', 1),
    ('ikesyo', 'triage', 1),
    ('astellingwerf', 'triage', 1),
    ('rarkins', 'maintainer', 0),
    ('JamieMagee', 'maintainer', 0),
    ('HonkingGoose', 'triage', 0)
on conflict (login) do update set role = excluded.role, active = excluded.active
