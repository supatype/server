-- The address of the project's own site, for a connection whose service sends people back to it, such as
-- after a payment. A person gives it beside the key and can change it on its own.
alter table integrations.connections add column site_address text;
