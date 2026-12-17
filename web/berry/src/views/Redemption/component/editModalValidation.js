import * as Yup from 'yup';

/** validationSchema checks the redemption form before submit using the create or edit rules. */
export const validationSchema = Yup.object().shape({
  is_edit: Yup.boolean(),
  name: Yup.string().required('名称 不能为空'),
  quota: Yup.number().min(0, '必须大于等于0'),
  count: Yup.number().when('is_edit', {
    is: false,
    then: (schema) => schema.min(1, '必须大于等于1'),
    otherwise: (schema) => schema
  })
});
