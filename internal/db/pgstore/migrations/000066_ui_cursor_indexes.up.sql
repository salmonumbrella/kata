CREATE INDEX idx_meta_attribution_ui_reset ON meta(value) WHERE substr(key,1,length('attribution_ui_reset.'))='attribution_ui_reset.';
CREATE INDEX idx_meta_project_stream_reset ON meta(value) WHERE substr(key,1,length('project_stream_reset.'))='project_stream_reset.';
