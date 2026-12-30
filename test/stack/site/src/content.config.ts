import { edityPage } from '@edity/astro/loaders';
import { defineFields, list, text } from '@edity/core';
import { defineCollection } from 'astro:content';

export const homeFields = defineFields({
  title: text({ maxChars: 60, maxLines: 2, maxLinesNarrow: 3 }),
  lead: text({ maxChars: 200, maxLines: 3, maxLinesNarrow: 6 }),
  breads: list(text({ maxChars: 40, maxLines: 1 }), { min: 1, max: 8 }),
});

export const collections = {
  home: defineCollection({ loader: edityPage(homeFields) }),
};
